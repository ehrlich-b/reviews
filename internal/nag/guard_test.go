package nag

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// guardHistory is n merged PRs in repo by author, each reviewed by reviewer, touching files.
func guardHistory(repo, author, reviewer string, n, first int, files ...string) []HistoryPR {
	var out []HistoryPR
	for i := 0; i < n; i++ {
		h := hist(repo, first+i, author, at(20, 9), files)
		if reviewer != "" {
			h.Reviewers[reviewer] = h.MergedAt.Add(-time.Hour)
		}
		out = append(out, h)
	}
	return out
}

// Fair share first: a cross-cutting author who has merged big changes in every repo
// is qualified everywhere and the most familiar with every file, but is over target; a reviewer qualified in the
// same repos is under it. On a High, multi-repo batch the under-target reviewer is picked: familiarity and
// qualification order people within "under target" and "over target", never across.
func TestFairShareFirstOverCrossCuttingAuthor(t *testing.T) {
	now := tuesday2pm
	repos := []string{"acme/agora", "acme/catalog", "acme/connect"}
	var h []HistoryPR
	for i, repo := range repos {
		// chuck wrote 3 merged PRs in each repo, over the batch's very files (reviewed by zed, the batch's author).
		h = append(h, guardHistory(repo, "chuck", "zed", 3, 100*i+1, "core/engine.go", "core/api.go")...)
		// rita reviewed 3 in each repo, elsewhere in the tree: qualified everywhere, not familiar.
		h = append(h, guardHistory(repo, "amy", "rita", 3, 100*i+10, "dossier/readme.go")...)
	}
	h = append(h, guardHistory("acme/catalog", "amy", "chuck", 12, 500, "lib/z.go")...) // chuck reviewed 12: done 12
	r := NewRouter(now, h)
	// Needing 30 units over a pool of 3 (zed, rita, chuck): target 10. chuck done 12 (over target, under 1.5×), rita 9.
	if r.Target("chuck") != 10 || r.OverTarget("chuck") {
		t.Fatalf("fixture: target %.1f, chuck done %d", r.Target("chuck"), r.Reviewed["chuck"])
	}
	var prs []RoutePR
	for _, repo := range repos {
		prs = append(prs, RoutePR{Repo: repo, Author: "zed", Tier: "high", Files: []string{"core/engine.go"}})
	}
	ranked := r.RankGroup(prs, nil, nil, nil)
	if len(ranked) != 2 || ranked[0].Login != "rita" || ranked[1].Login != "chuck" || ranked[1].Path < HighPathFloor || ranked[0].Path >= HighPathFloor {
		t.Fatalf("ranking %v: want rita (under target) before chuck (over target, most familiar)", ranked)
	}
	// Qualified in fewer of the batch's repos doesn't lose to someone over target either: chuck also wrote 3 in bolt,
	// where rita isn't qualified (target 11: chuck owes -1, rita 2).
	r2 := NewRouter(now, append(h, guardHistory("acme/bolt", "chuck", "zed", 3, 900, "core/engine.go")...))
	withBolt := append(prs, RoutePR{Repo: "acme/bolt", Author: "zed", Tier: "high", Files: []string{"core/engine.go"}})
	if got := r2.RankGroup(withBolt, nil, nil, nil); got[0].Login != "rita" || len(r2.QualifiedRepos("chuck")) != 4 || len(r2.QualifiedRepos("rita")) != 3 {
		t.Fatalf("with bolt in the batch: %v", logins(got))
	}

	// The planner routes the batch to rita.
	p := &Planner{Now: now, Router: r, People: people("chuck", "rita", "zed", "amy"), Shadow: true}
	var batch []PlanPR
	for i, repo := range repos {
		pr := oldPRn(2000 + i)
		pr.Repo, pr.Group, pr.GroupLabel, pr.Tier = repo, "ABC-6202", "ABC-6202", "high"
		pr.Facts.Author, pr.Facts.Files = "zed", []string{"core/engine.go"}
		batch = append(batch, pr)
	}
	if got := recipients(p.Plan(batch)); got != "rita/routed,rita/routed,rita/routed" {
		t.Fatalf("batch went to %s, want rita", got)
	}
}

// guardPlanner: in acme/catalog, ann has done 20 (over 1.5× the target of 10) and bea 3; cy is in the overall pool
// through acme/bolt only, with 3.
func guardPlanner() *Planner {
	now := tuesday2pm
	h := guardHistory("acme/catalog", "alice", "ann", 20, 1)
	h = append(h, guardHistory("acme/catalog", "alice", "bea", 3, 100)...)
	h = append(h, guardHistory("acme/bolt", "alice", "cy", 3, 200)...)
	h = append(h, waitingDemand(4)...)
	return &Planner{Now: now, Router: NewRouter(now, h), People: people("ann", "bea", "cy", "alice"), Shadow: true,
		RoleDays: map[string][]string{}, Listings: map[string][]string{}}
}

func atCap(p *Planner, login string) {
	for i := 0; i < RoutedCap; i++ {
		p.RoleDays[fmt.Sprintf("acme/x#%d|%s|routed", i, login)] = []string{"2026-11-03"}
	}
}

// The over-target guard: someone who has done at least OverTargetRatio × their target in the last 28
// days isn't routed a batch while anyone else can take it: qualified people under the guard, then the overall pool
// under it, then nobody ("everyone qualified is over target" on /nag, never in a DM).
func TestOverTargetGuard(t *testing.T) {
	p := guardPlanner()
	if !p.Router.OverTarget("ann") || p.Router.OverTarget("bea") || p.Router.OverTarget("cy") || OverTargetRatio != 1.5 {
		t.Fatalf("fixture: target %.1f, done %v", p.Router.Target("ann"), p.Router.Reviewed)
	}
	// bea is at today's cap: ann is the only qualified person left, and over target. The overall pool's cy takes it.
	atCap(p, "bea")
	es := p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "cy/routed" || !strings.Contains(es[0].Why, "overall pool") ||
		!strings.Contains(es[0].Why, "skipped, over target: ann") || !strings.Contains(es[0].Why, "skipped at today's cap: bea") {
		t.Fatalf("got %s %q: want cy from the overall pool, ann skipped over target", got, es[0].Why)
	}
	// cy at the cap too: nobody, and the page says why, the dominant cause first (two at the cap, one over
	// target, so not "everyone qualified is over target").
	p = guardPlanner()
	atCap(p, "bea")
	atCap(p, "cy")
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "nobody/routed" || es[0].Suppressed != "no-room" ||
		es[0].Why != "nobody has room today (at today's cap: bea cy; over target: ann)" {
		t.Fatalf("got %s %+v: want nobody, nobody has room today", got, es)
	}
	// bea and cy away: ann is the only one left, so over target is the whole reason.
	p = guardPlanner()
	p.Away = func(l string) bool { return l == "bea" || l == "cy" }
	es = p.Plan([]PlanPR{oldPRn(50)})
	if got := recipients(es); got != "nobody/routed" || es[0].Suppressed != "over-target" || es[0].Why != "everyone qualified is over target: ann" {
		t.Fatalf("got %s %+v: want nobody, everyone qualified is over target", got, es)
	}
	// With bea free she takes it, and ann is never asked.
	p = guardPlanner()
	if es := p.Plan([]PlanPR{oldPRn(50)}); recipients(es) != "bea/routed" {
		t.Fatalf("bea free: %s", recipients(es))
	}
}

// The guard never applies to an explicit request, a PR back with whoever requested changes, a batch someone acked,
// or a batch someone holds from an earlier day: those stay with ann however much she has done.
func TestOverTargetGuardExemptions(t *testing.T) {
	// Asked to review.
	p := guardPlanner()
	pr := oldPRn(60)
	pr.Facts.Requested = []string{"ann"}
	if got := recipients(p.Plan([]PlanPR{pr})); got != "ann/requested" {
		t.Fatalf("requested: %s", got)
	}
	// Back after changes she requested.
	p = guardPlanner()
	pr = oldPRn(61)
	pr.Facts.Reviews = []Review{rv("ann", "CHANGES_REQUESTED", at(27, 9))}
	pr.Facts.LastCommitAt = at(28, 9)
	if got := recipients(p.Plan([]PlanPR{pr})); got != "ann/changes-addressed" {
		t.Fatalf("changes addressed: %s", got)
	}
	// Acked.
	p = guardPlanner()
	p.Acked = map[string]time.Time{"acme/catalog#62|ann": tuesday2pm.Add(-time.Hour)}
	if got := recipients(p.Plan([]PlanPR{oldPRn(62)})); got != "ann/routed" {
		t.Fatalf("acked: %s", got)
	}
	// Held from yesterday: she was listed the batch and requested changes on one of its PRs (with its author now),
	// so the rest stays with her.
	p = guardPlanner()
	a, b := oldPRn(63), oldPRn(64)
	a.Group, a.GroupLabel, b.Group, b.GroupLabel = "ABC-9", "ABC-9", "ABC-9", "ABC-9"
	a.Facts.Reviews = []Review{rv("ann", "CHANGES_REQUESTED", tuesday2pm.Add(-3*time.Hour))}
	for _, k := range []string{a.key(), b.key()} {
		p.Listings[k+"|ann"] = []string{"2026-11-02"}
		p.RoleDays[k+"|ann|routed"] = []string{"2026-11-02"}
	}
	es := p.Plan([]PlanPR{a, b})
	if got := recipients(es); got != "ann/routed" || es[0].Number != 64 {
		t.Fatalf("held: %s", got)
	}
}

// A batch that comes back counts toward the cap. In the fixture ABC-6202 was listed to gemma on 11/6 and 11/9, one
// PR of it to chet on 11/9 and 11/10, all of it to Jarvis on 11/11; chet requested changes on another PR of it on
// 11/10, so he hadn't missed it. A tick on 11/12 that hands ABC-6202 back to chet must not treat it as held since
// 11/9 (outside his cap) and then also hand him ABC-6645 (L): that would be 6 units newly routed in a day against a
// cap of 4. The cap counts a batch that has gone to someone else since as new work, and /nag's column counts
// exactly what the cap counts.
func TestCapCountsABatchThatCameBack(t *testing.T) {
	now := time.Date(2026, 11, 12, 14, 8, 31, 0, time.UTC)
	repos := []string{"acme/agora", "acme/catalog", "acme/connect", "acme/cms"}
	var h []HistoryPR
	n := 1
	for _, repo := range repos {
		for who, k := range map[string]int{"chet": 3, "Jarvis": 5, "gemma": 5, "nico": 5} {
			for i := 0; i < k; i++ {
				h = append(h, hist(repo, n, "amy", time.Date(2026, 11, 1, 15, 0, 0, 0, time.UTC), []string{"x.go"}, who))
				n++
			}
		}
	}
	// chet did 12, the others 20: target 18, so chet owes the most and is first for both batches, under the guard.
	mk := func(repo string, num, lines int, group string, since time.Time) PlanPR {
		return PlanPR{Repo: repo, Number: num, Title: group + ": x", URL: "u", Tier: "standard", Lines: lines, Group: group, GroupLabel: group,
			Facts: Facts{Author: "scout-dev", AuthorKind: "human", CreatedAt: since, LastCommitAt: since, Files: []string{"x.go"}}}
	}
	nov3 := time.Date(2026, 11, 3, 18, 10, 0, 0, time.UTC)
	nov9 := time.Date(2026, 11, 9, 18, 42, 0, 0, time.UTC)
	var prs []PlanPR
	for _, k := range []struct {
		repo string
		num  int
	}{{"acme/agora", 819}, {"acme/agora", 820}, {"acme/agora", 821}, {"acme/connect", 2116}, {"acme/connect", 2117},
		{"acme/catalog", 2326}, {"acme/catalog", 2327}, {"acme/catalog", 2328}, {"acme/catalog", 2329}} {
		prs = append(prs, mk(k.repo, k.num, 700, "ABC-6202", nov3))
	}
	c2329 := &prs[len(prs)-1]
	c2329.Facts.Reviews = []Review{rv("chet", "CHANGES_REQUESTED", time.Date(2026, 11, 10, 16, 0, 0, 0, time.UTC))}
	c2329.Facts.LastCommitAt = time.Date(2026, 11, 12, 13, 0, 0, 0, time.UTC) // pushed since: back to chet
	prs = append(prs, mk("acme/cms", 2008, 52, "ABC-6645", nov9), mk("acme/catalog", 2544, 2108, "ABC-6645", nov9),
		mk("acme/connect", 2327, 988, "ABC-6645", nov9))

	listings, roleDays := map[string][]string{}, map[string][]string{}
	list := func(login, role string, days []string, keys ...string) {
		for _, k := range keys {
			listings[k+"|"+login] = append(listings[k+"|"+login], days...)
			roleDays[k+"|"+login+"|"+role] = append(roleDays[k+"|"+login+"|"+role], days...)
		}
	}
	list("gemma", "routed", []string{"2026-11-06", "2026-11-09"}, "acme/agora#819", "acme/agora#821", "acme/catalog#2326")
	list("chet", "backup", []string{"2026-11-09", "2026-11-10"}, "acme/catalog#2326")
	list("Jarvis", "backup", []string{"2026-11-11"}, "acme/agora#820", "acme/agora#821", "acme/connect#2116",
		"acme/connect#2117", "acme/catalog#2326", "acme/catalog#2327", "acme/catalog#2328", "acme/catalog#2329")
	planner := func(at time.Time) *Planner {
		return &Planner{Now: at, Router: NewRouter(at, h), People: people("chet", "Jarvis", "gemma", "nico", "scout-dev"),
			Shadow: true, Listings: clone(listings), RoleDays: clone(roleDays)}
	}

	// The 9:08 tick: ABC-6202 back to chet counts 3 units; ABC-6645 would take him to 6 and goes on.
	p := planner(now)
	if p.Router.OverTarget("chet") || p.Router.Target("chet") <= float64(p.Router.Reviewed["chet"]) {
		t.Fatalf("fixture: chet must be under target, under the guard")
	}
	es := p.Plan(prs)
	with := map[string]string{}
	for _, e := range es {
		if e.Court == "reviewer" && e.Recipient != "nobody" {
			with[e.PRKey()] = e.Recipient
			if e.Number == 2544 && !strings.Contains(e.Why, "skipped at today's cap: chet") {
				t.Errorf("ABC-6645's line doesn't say chet was at the cap: %q", e.Why)
			}
		}
	}
	if with["acme/agora#819"] != "chet" || with["acme/catalog#2544"] == "chet" || with["acme/catalog#2544"] == "" || p.NewToday["chet"] != 3 {
		t.Fatalf("with %v, new today %v: want ABC-6202 back with chet (3 units, counted) and ABC-6645 to someone else", with, p.NewToday)
	}

	// The next tick (and /nag) seeds today's cap from the rows that tick wrote: the same 3 units, not 6.
	for _, e := range es {
		if e.Recipient != "nobody" && e.Suppressed == "" && e.Court == "reviewer" {
			listings[e.PRKey()+"|"+e.Recipient] = append(listings[e.PRKey()+"|"+e.Recipient], "2026-11-12")
			roleDays[e.PRKey()+"|"+e.Recipient+"|"+e.Role] = append(roleDays[e.PRKey()+"|"+e.Recipient+"|"+e.Role], "2026-11-12")
		}
	}
	next := planner(now.Add(5 * time.Minute))
	next.Plan(prs)
	if next.NewToday["chet"] != 3 {
		t.Fatalf("next tick's new today for chet = %d, want the 3 units the cap counted", next.NewToday["chet"])
	}

	// The rows the old tick wrote (both batches to chet) read honestly: 6 units new today, over the cap, and a
	// further batch doesn't go to him.
	list("chet", "backup", []string{"2026-11-12"}, "acme/agora#819", "acme/agora#820", "acme/agora#821",
		"acme/connect#2116", "acme/connect#2117", "acme/catalog#2327", "acme/catalog#2328", "acme/cms#2008",
		"acme/catalog#2544", "acme/connect#2327")
	listings["acme/catalog#2326|chet"] = append(listings["acme/catalog#2326|chet"], "2026-11-12")
	roleDays["acme/catalog#2326|chet|backup"] = append(roleDays["acme/catalog#2326|chet|backup"], "2026-11-12")
	page := planner(time.Date(2026, 11, 12, 18, 11, 0, 0, time.UTC))
	page.Plan(prs)
	if page.NewToday["chet"] != 6 {
		t.Fatalf("/nag's new today for chet = %d, want 6 (what really happened)", page.NewToday["chet"])
	}
}

func clone(m map[string][]string) map[string][]string {
	out := map[string][]string{}
	for k, v := range m {
		out[k] = append([]string(nil), v...)
	}
	return out
}
