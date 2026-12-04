package nag

import (
	"strings"
	"testing"
	"time"
)

// teamPlanner: alice (team red, with tm1 and tm2) authors in acme/catalog. tm1 and tm2 have each done done[0] and
// done[1] reviews there; xo (team blue) has done 3, so xo owes the most. tm3 (red) is in the pool through acme/bolt
// only, not qualified in acme/catalog. Demand puts the even share near 10.
func teamPlanner(done ...int) *Planner {
	now := tuesday2pm
	h := guardHistory("acme/catalog", "zed", "tm1", done[0], 1)
	h = append(h, guardHistory("acme/catalog", "zed", "tm2", done[1], 100)...)
	h = append(h, guardHistory("acme/catalog", "zed", "xo", 3, 200)...)
	h = append(h, guardHistory("acme/catalog", "zed", "yu", 4, 300)...)
	h = append(h, waitingDemand(33-done[0]-done[1])...)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("alice", "tm1", "tm2", "tm3", "xo", "yu", "sam"), Shadow: true,
		RoleDays: map[string][]string{}, Listings: map[string][]string{},
		Teams: map[string][]string{"red": {"alice", "tm1", "tm2"}, "blue": {"xo", "yu"}, "sigma": {"sam", "xo"}}}
}

// Teammates first, with the guard and cap still applied: tm1, alice's teammate, is picked over
// xo, who owes more but is on another team, and /nag's why says so.
func TestTeammateBeforeCrossTeamWhoOwesMore(t *testing.T) {
	p := teamPlanner(6, 7)
	if p.Router.Target("xo") != 10 || p.Router.OverTarget("tm1") {
		t.Fatalf("fixture: target %.1f, done %v", p.Router.Target("xo"), p.Router.Reviewed)
	}
	es := p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "tm1/routed" || !strings.HasPrefix(es[0].Why, "teammate (red), owes 4.0") {
		t.Fatalf("got %s %q: want tm1, teammate (red), ahead of xo who owes 7", got, es[0].Why)
	}
	// Inside the teammates today's order holds: tm2 owes less than tm1, so tm1 first.
	if r := p.Router.RankGroup(routePRs([]courtPR{{PlanPR: oldPRn(50)}}), nil, nil, nil); strings.Join(logins(r), ",") != "tm1,tm2,xo,yu" {
		t.Fatalf("ranking %v: want teammates tm1, tm2 first, then xo, yu by what they owe", logins(r))
	}
}

// The guard still applies to teammates. tm1 (done 16, over 1.5× the target of 10) knows the High PR's files and so
// ranks first among the teammates; tm2 (done 12) is over target but under the guard. tm1 is passed and the batch goes
// to the next teammate, tm2, ahead of xo and yu who owe more: teammates come before the fair-share band. With tm2 over
// the guard too, it goes across teams.
func TestTeammateOverTheGuardGoesToTheNextTeammate(t *testing.T) {
	mk := func(tm2 int) *Planner {
		p := teamPlanner(0, 0)
		h := guardHistory("acme/catalog", "zed", "tm1", 16, 1, "core/a.go")
		h = append(h, guardHistory("acme/catalog", "zed", "tm2", tm2, 100, "dossier/b.go")...)
		h = append(h, guardHistory("acme/catalog", "zed", "xo", 3, 200, "dossier/b.go")...)
		h = append(h, guardHistory("acme/catalog", "zed", "yu", 4, 300, "dossier/b.go")...)
		p.Router = NewRouter(tuesday2pm, append(h, waitingDemand(17-tm2)...))
		return p
	}
	pr := oldPRn(50)
	pr.Tier, pr.Facts.Files = "high", []string{"core/a.go"}
	p := mk(12)
	if p.Router.Target("tm1") != 10 || !p.Router.OverTarget("tm1") || p.Router.OverTarget("tm2") {
		t.Fatalf("fixture: target %.1f, done %v", p.Router.Target("tm1"), p.Router.Reviewed)
	}
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "tm2/routed" || !strings.HasPrefix(es[0].Why, "teammate (red)") || !strings.Contains(es[0].Why, "skipped, over target: tm1") {
		t.Fatalf("got %s %q: want tm2, tm1 skipped over target", got, es[0].Why)
	}
	p = mk(15)
	es = p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "xo/routed" || !strings.Contains(es[0].Why, "teammates passed (red): tm1 over target, tm2 over target") {
		t.Fatalf("got %s %q: want xo (owes the most across teams), both teammates over the guard", got, es[0].Why)
	}
}

// The cap still applies to teammates: with every teammate at today's cap the batch goes across teams, by fair share,
// and the why says why the teammates were passed.
func TestTeammatesAtTheCapGoAcrossTeams(t *testing.T) {
	p := teamPlanner(6, 7)
	atCap(p, "tm1")
	atCap(p, "tm2")
	es := p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "xo/routed" || !strings.Contains(es[0].Why, "teammates passed (red): tm1 at today's cap, tm2 at today's cap") {
		t.Fatalf("got %s %q: want xo, teammates passed at the cap", got, es[0].Why)
	}
	// One teammate away, the other at the cap.
	p = teamPlanner(6, 7)
	atCap(p, "tm2")
	p.Away = func(l string) bool { return l == "tm1" }
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "xo/routed" || !strings.Contains(es[0].Why, "teammates passed (red): tm1 away, tm2 at today's cap") {
		t.Fatalf("got %s %q: want xo, tm1 away and tm2 at the cap", got, es[0].Why)
	}
	// Both struck (the admin's strike takes them out of the pool too): "away", not "no teammate in the pool".
	p = teamPlanner(6, 7)
	p.Away = func(l string) bool { return l == "tm1" || l == "tm2" }
	p.Router.Strike(func(l string) bool { return l == "tm1" || l == "tm2" })
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "xo/routed" || !strings.Contains(es[0].Why, "teammates passed (red): tm1 away, tm2 away") {
		t.Fatalf("got %s %q: want xo, both teammates away", got, es[0].Why)
	}
}

// An author on no team routes exactly as before: xo, who owes the most.
func TestAuthorOnNoTeamRoutesAsToday(t *testing.T) {
	p := teamPlanner(6, 7)
	pr := oldPRn(50)
	pr.Facts.Author = "nell"
	es := p.Plan([]PlanPR{pr})
	if got := recipients(es); got != "xo/routed" || strings.Contains(es[0].Why, "teammate") {
		t.Fatalf("got %s %q: want xo, as today", got, es[0].Why)
	}
	p.Teams = nil
	if got := recipients(p.Plan([]PlanPR{pr})); got != "xo/routed" {
		t.Fatalf("no roster: %s", got)
	}
}

// A teammate needs no QualifyMin reviews in the repo (team context outranks repo history), but must be in the pool:
// tm3, in the pool through acme/bolt only, is picked over xo, qualified in acme/catalog.
func TestUnqualifiedTeammateBeforeQualifiedStranger(t *testing.T) {
	p := teamPlanner(6, 7)
	p.Router = NewRouter(tuesday2pm, append(guardHistory("acme/bolt", "zed", "tm3", 3, 900),
		append(guardHistory("acme/catalog", "zed", "xo", 3, 200), append(guardHistory("acme/catalog", "zed", "yu", 4, 300), waitingDemand(20)...)...)...))
	p.Teams["red"] = []string{"alice", "tm3"}
	if p.Router.Qualified("acme/catalog", "tm3") || !p.Router.InPool("tm3") {
		t.Fatalf("fixture: tm3 qualified %v, in pool %v", p.Router.Qualified("acme/catalog", "tm3"), p.Router.InPool("tm3"))
	}
	es := p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "tm3/routed" || !strings.HasPrefix(es[0].Why, "teammate (red)") {
		t.Fatalf("got %s %q: want tm3, an unqualified teammate", got, es[0].Why)
	}
	// Not in the pool (no reviews anywhere): never a candidate; the spill says so.
	p = teamPlanner(6, 7)
	p.Router = NewRouter(tuesday2pm, append(guardHistory("acme/catalog", "zed", "xo", 3, 200), append(guardHistory("acme/catalog", "zed", "yu", 4, 300), waitingDemand(20)...)...))
	p.Teams["red"] = []string{"alice", "tm9"}
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "xo/routed" || !strings.Contains(es[0].Why, "no teammate in the pool (red)") {
		t.Fatalf("got %s %q: want xo, no teammate in the pool", got, es[0].Why)
	}
}

// Precedence: an explicit GitHub review request beats a teammate.
func TestGitHubRequestBeatsTeammate(t *testing.T) {
	p := teamPlanner(6, 7)
	pr := oldPRn(50)
	pr.Facts.Requested = []string{"yu"}
	if got := recipients(p.Plan([]PlanPR{pr})); got != "yu/requested" {
		t.Fatalf("got %s: want yu, asked on GitHub", got)
	}
}

// Precedence: a batch someone holds from an earlier day stays with them, teammates or not. xo was listed ABC-9
// yesterday and requested changes on one of its PRs (with its author now), so the rest stays with xo.
func TestHeldBatchStaysWithItsHolder(t *testing.T) {
	p := teamPlanner(6, 7)
	a, b := oldPRn(63), oldPRn(64)
	a.Group, a.GroupLabel, b.Group, b.GroupLabel = "ABC-9", "ABC-9", "ABC-9", "ABC-9"
	a.Facts.Reviews = []Review{rv("xo", "CHANGES_REQUESTED", tuesday2pm.Add(-3*time.Hour))}
	for _, k := range []string{a.key(), b.key()} {
		p.Listings[k+"|xo"] = []string{"2026-11-02"}
		p.RoleDays[k+"|xo|routed"] = []string{"2026-11-02"}
	}
	es := p.Plan([]PlanPR{a, b})
	if got := recipients(es); got != "xo/routed" || es[0].Number != 64 || strings.Contains(es[0].Why, "teammates passed") {
		t.Fatalf("held: %s %q, want xo to keep it", got, es[0].Why)
	}
}
