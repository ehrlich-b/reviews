package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// reviewed is n merged PRs in repo by author, each reviewed by reviewer, ready and merged on day.
func reviewed(repo, author, reviewer string, n, day int) []HistoryPR {
	var out []HistoryPR
	for i := 0; i < n; i++ {
		out = append(out, hist(repo, 100*day+i, author, at(day, 9), []string{"pkg/a.go"}, reviewer))
	}
	return out
}

func logins(ss []Scored) []string {
	var out []string
	for _, s := range ss {
		out = append(out, s.Login)
	}
	return out
}

func TestFairShareRouter(t *testing.T) {
	now := at(30, 12)
	tests := []struct {
		name    string
		history [][]HistoryPR
		repo    string
		author  string
		load    map[string]int
		check   func(t *testing.T, r *Router, ranked, picks []Scored, capped []string)
	}{
		{
			name: "the author is never picked, however much they owe",
			// alice authored 10 merged PRs and reviewed only 3 in another repo: she's in the pool, qualified here,
			// and owes the most, so only the author rule keeps her out.
			history: [][]HistoryPR{reviewed("acme/catalog", "alice", "bob", 10, 20), reviewed("acme/catalog", "dave", "carol", 3, 21),
				reviewed("acme/bolt", "erin", "alice", 3, 22)},
			repo: "acme/catalog", author: "alice",
			check: func(t *testing.T, r *Router, ranked, picks []Scored, capped []string) {
				if !r.Qualified("acme/catalog", "alice") || !r.pool["alice"] {
					t.Fatal("alice should be in the pool and qualified by her merged PRs")
				}
				if top := r.Rank("acme/catalog", "zed", nil, "standard", nil, nil); top[0].Login != "alice" {
					t.Fatalf("for another author alice should rank first: %v", logins(top))
				}
				for _, s := range ranked {
					if s.Login == "alice" {
						t.Fatalf("author ranked: %v", logins(ranked))
					}
				}
				if len(picks) != 2 {
					t.Fatalf("picks = %v", logins(picks))
				}
			},
		},
		{
			name: "someone above their target loses to someone below it",
			// bob reviewed 10, carol 3; neither authors, so both have the same target.
			history: [][]HistoryPR{reviewed("acme/catalog", "erin", "bob", 10, 20), reviewed("acme/catalog", "erin", "carol", 3, 21)},
			repo:    "acme/catalog", author: "erin",
			check: func(t *testing.T, r *Router, ranked, picks []Scored, capped []string) {
				if picks[0].Login != "carol" || picks[0].Owes <= picks[1].Owes {
					t.Fatalf("picks %+v", picks)
				}
				if bob := picks[1]; bob.Login != "bob" || bob.Owes >= 0 {
					t.Fatalf("bob should be above target: %+v", bob)
				}
			},
		},
		{
			name:    "the cap holds",
			history: [][]HistoryPR{reviewed("acme/catalog", "erin", "bob", 10, 20), reviewed("acme/catalog", "erin", "carol", 3, 21), reviewed("acme/catalog", "erin", "dave", 5, 22)},
			repo:    "acme/catalog", author: "erin",
			load: map[string]int{"carol": RoutedCap},
			check: func(t *testing.T, r *Router, ranked, picks []Scored, capped []string) {
				if fmt.Sprint(logins(picks)) != "[dave bob]" || fmt.Sprint(capped) != "[carol]" {
					t.Fatalf("picks %v capped %v", logins(picks), capped)
				}
			},
		},
		{
			name: "a repo with one qualified person falls back to the overall pool",
			history: [][]HistoryPR{reviewed("acme/galaxy", "erin", "bob", 3, 20),
				reviewed("acme/catalog", "erin", "carol", 4, 21), reviewed("acme/catalog", "erin", "dave", 5, 22)},
			repo: "acme/galaxy", author: "erin",
			check: func(t *testing.T, r *Router, ranked, picks []Scored, capped []string) {
				if len(ranked) != 3 || !ranked[0].Fallback {
					t.Fatalf("ranked %+v", ranked)
				}
				if fmt.Sprint(logins(picks)) != "[bob carol]" {
					t.Fatalf("picks %v", logins(picks))
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var h []HistoryPR
			for _, part := range tt.history {
				h = append(h, part...)
			}
			r := NewRouter(now, h)
			ranked := r.Rank(tt.repo, tt.author, []string{"pkg/a.go"}, "standard", nil, nil)
			picks, capped := pickTop(ranked, nil, tt.load)
			tt.check(t, r, ranked, picks, capped)
		})
	}
}

// What the plan already handed someone counts as done, so the next PR goes to whoever owes more by then.
func TestHandedCountsAsDone(t *testing.T) {
	now := at(30, 12)
	h := append(reviewed("acme/catalog", "erin", "bob", 3, 20), reviewed("acme/catalog", "erin", "carol", 4, 21)...)
	r := NewRouter(now, h)
	first := r.Rank("acme/catalog", "erin", nil, "standard", nil, nil)
	again := r.Rank("acme/catalog", "erin", nil, "standard", nil, map[string]int{"bob": 2})
	if first[0].Login != "bob" || again[0].Login != "carol" {
		t.Fatalf("first %v, after handing bob 2: %v", logins(first), logins(again))
	}
}

// High tier: someone who knows the files sorts first even if they owe less, as long as both are under target (fair
// share first): once they're over it, familiarity no longer lifts them.
func TestHighTierPrefersPathFamiliarity(t *testing.T) {
	now := at(30, 12)
	h := append(reviewed("acme/catalog", "erin", "bob", 6, 20), reviewed("acme/catalog", "erin", "carol", 3, 21)...)
	for i := range h[:6] {
		h[i].Files = []string{"db/z.go"}
	}
	for i := 6; i < len(h); i++ {
		h[i].Files = []string{"ui/q.go"}
	}
	dave := reviewed("acme/catalog", "erin", "dave", 12, 22) // target 7: bob owes 1, carol 4
	for i := range dave {
		dave[i].Number += 50
		dave[i].Files = []string{"ui/q.go"}
	}
	r := NewRouter(now, append(h, dave...))
	if got := r.Rank("acme/catalog", "erin", []string{"db/z.go"}, "standard", nil, nil)[0].Login; got != "carol" {
		t.Fatalf("standard first = %s", got)
	}
	if got := r.Rank("acme/catalog", "erin", []string{"db/z.go"}, "high", nil, nil)[0].Login; got != "bob" {
		t.Fatalf("high first = %s", got)
	}
	// Two more units handed to bob put him over target: the High preference doesn't put him ahead of carol.
	if got := r.Rank("acme/catalog", "erin", []string{"db/z.go"}, "high", nil, map[string]int{"bob": 2}); got[0].Login != "carol" || got[1].Owes >= 0 {
		t.Fatalf("high with bob over target = %v", logins(got))
	}
}

// A first review waiting more than 10 working days is routed like any other: the #reviews start date bounds the
// backlog now, and the author hears only that it's open too long.
func TestStaleFirstReviewIsRouted(t *testing.T) {
	p := backoffPlanner(nil)
	p.OpenDays = 7
	p.People = people("alice", "bob", "carol")
	old := time.Date(2026, 10, 19, 13, 0, 0, 0, time.UTC) // 11 working days before Tuesday 11/03 14:00 New York
	es := p.Plan([]PlanPR{planPR(60, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: old, LastCommitAt: old}, "standard")})
	if got := recipients(es); got != "bob/routed,alice/open-too-long" {
		t.Fatalf("stale PR planned as %s", got)
	}
	for _, e := range es {
		if e.Role == "stale" || strings.Contains(e.Reason, "close it or ask someone") {
			t.Fatalf("stale author entry: %+v", e)
		}
	}
}

// Someone who only authors in a repo owes the most on paper, but isn't a reviewer: never picked.
func TestAuthorOutsideThePoolIsNotPicked(t *testing.T) {
	now := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
	at := now.Add(-5 * 24 * time.Hour)
	var history []HistoryPR
	for i := 0; i < 8; i++ {
		history = append(history,
			HistoryPR{Repo: "acme/catalog", Number: 100 + i, Author: "founder", ReadyAt: at, MergedAt: at, Reviewers: map[string]time.Time{"bea": at, "cal": at}})
	}
	r := NewRouter(now, history)
	if !r.Qualified("acme/catalog", "founder") {
		t.Fatal("founder should be qualified by authoring")
	}
	for _, s := range r.Rank("acme/catalog", "someone", nil, "standard", nil, nil) {
		if s.Login == "founder" {
			t.Fatalf("picked a person outside the pool: %+v", s)
		}
	}
}

// Someone an earlier router listed for a PR, whom this one doesn't rank, keeps it: the PR doesn't silently move.
func TestEarlierListingStaysAfterRanking(t *testing.T) {
	p := backoffPlanner(map[string][]string{"acme/catalog#50|dana": {"2026-11-03"}})
	p.People = people("bob", "carol", "dana", "admin-login")
	p.Router = NewRouter(p.Now, []HistoryPR{hist("acme/catalog", 1, "alice", at(20, 9), nil, "bob", "carol"),
		hist("acme/catalog", 2, "alice", at(21, 9), nil, "bob", "carol"), hist("acme/catalog", 3, "alice", at(21, 9), nil, "bob", "carol"),
		hist("acme/catalog", 4, "alice", at(21, 9), nil, "carol"), hist("acme/catalog", 9, "alice", at(22, 9), nil, "dana"),
		hist("acme/bolt", 10, "alice", at(22, 9), nil, "dana"), hist("acme/bolt", 11, "alice", at(22, 9), nil, "dana")})
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "dana/routed" {
		t.Fatalf("plan %s: dana, listed before, must keep the PR", got)
	}
	// A missed digest since (yesterday's): he's passed over like anyone ranked, and the next pick hears with the
	// reroute named.
	p.Listings["acme/catalog#50|dana"] = []string{"2026-11-02", "2026-11-03"}
	if es := p.Plan([]PlanPR{oldPR()}); recipients(es) != "bob/backup,dana/moved-on" || !strings.Contains(es[0].Why, "re-routed from dana") {
		t.Fatalf("plan %s: want bob as dana's backup", recipients(es))
	}
}

// A PR handed to someone before it's due counts in their load. Only the shadow plan shows it, marked not-due; the
// live plan is unchanged.
func TestNotDueShownOnlyInShadow(t *testing.T) {
	fresh := tuesday2pm.Add(-2 * time.Hour)
	pr := planPR(70, "x", Facts{Author: "alice", AuthorKind: "human", CreatedAt: fresh, LastCommitAt: fresh}, "standard")
	live := backoffPlanner(nil)
	if es := live.Plan([]PlanPR{pr}); len(es) != 0 || live.Load["bob"] != 1 || live.Handed["bob"] != 1 {
		t.Fatalf("live plan %s, load %v: want nothing due and bob holding it", recipients(es), live.Load)
	}
	shadow := backoffPlanner(nil)
	shadow.Shadow = true
	es := shadow.Plan([]PlanPR{pr})
	if recipients(es) != "bob/routed" || es[0].Suppressed != "not-due" || shadow.Load["bob"] != 1 || shadow.Handed["bob"] != 1 {
		t.Fatalf("shadow plan %s %+v, load %v: want bob/routed marked not-due, same load", recipients(es), es, shadow.Load)
	}
}

// Stickiness never reaches past the pool: someone who only authors stays out however they got listed, and the
// admin is never routed a PR, even one an earlier run escalated to them.
func TestListingOutsideThePoolIsNotKept(t *testing.T) {
	p := backoffPlanner(map[string][]string{"acme/catalog#50|ceo": {"2026-11-02"}})
	p.People = people("bob", "carol", "admin-login", "ceo")
	if got := recipients(p.Plan([]PlanPR{oldPR()})); strings.Contains(got, "ceo") {
		t.Fatalf("plan %s: ceo is outside the pool", got)
	}
	away := func(l string) bool { return l == "bob" || l == "carol" }
	p = backoffPlanner(map[string][]string{"acme/catalog#50|admin-login": {"2026-11-02"}})
	p.Away = away
	if got := recipients(p.Plan([]PlanPR{oldPR()})); got != "nobody/routed" {
		t.Fatalf("plan %s: an earlier escalation must not make the admin a routed reviewer", got)
	}
}

// The target is the even share for everyone: what someone authored neither raises nor lowers it.
func TestTargetIsTheEvenShare(t *testing.T) {
	now := at(30, 12)
	h := [][]HistoryPR{reviewed("acme/catalog", "zed", "bob", 40, 20), reviewed("acme/catalog", "erin", "carol", 3, 21),
		reviewed("acme/catalog", "erin", "dave", 3, 22), reviewed("acme/catalog", "erin", "zed", 3, 23)}
	var all []HistoryPR
	for _, part := range h {
		all = append(all, part...)
	}
	r := NewRouter(now, all)
	even := r.Even() // 49 PRs over a pool of 4
	if r.Authored["zed"] != 40 || r.Authored["carol"] != 0 {
		t.Fatalf("authored %v", r.Authored)
	}
	for _, l := range []string{"zed", "carol", "bob", "erin"} {
		if r.Target(l) != even {
			t.Fatalf("%s target %.2f, even %.2f", l, r.Target(l), even)
		}
	}
	// zed reviewed 3, as carol and dave did: authoring 40 doesn't put him first, and bob, who reviewed 40, owes least.
	ranked := r.Rank("acme/catalog", "erin", nil, "standard", nil, nil)
	if fmt.Sprint(logins(ranked)) != "[carol dave zed bob]" {
		t.Fatalf("ranked %v", logins(ranked))
	}
}

// waitingDemand is n open PRs that started needing review in LoadWindow and nobody has reviewed: demand that raises
// the even share, so a small fixture's reviewers aren't all over the over-target guard.
func waitingDemand(n int) []HistoryPR {
	var out []HistoryPR
	for i := 0; i < n; i++ {
		out = append(out, HistoryPR{Repo: "acme/other", Number: 9000 + i, Author: "zoe", ReadyAt: at(22, 9)})
	}
	return out
}
