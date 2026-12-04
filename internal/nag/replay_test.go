package nag

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// simPR is a PR as the replay sees it: humans only, the author removed from its reviewers.
type simPR struct {
	Repo    string
	Number  int
	Author  string
	Ready   time.Time
	Merged  time.Time
	Files   []string
	Reviews map[string]time.Time // first review per reviewer
	first   string               // first reviewer, "" if none
}

func (p *simPR) finish() {
	var at time.Time
	for l, t := range p.Reviews {
		if p.first == "" || t.Before(at) || (t.Equal(at) && l < p.first) {
			p.first, at = l, t
		}
	}
}

// slot is how long a routed review occupies the reviewer's cap: until the PR's actual first review (at most 5
// days), or 2 days if it never had one.
func (p simPR) slot() time.Duration {
	if p.first == "" {
		return 48 * time.Hour
	}
	return min(p.Reviews[p.first].Sub(p.Ready), 5*24*time.Hour)
}

type policy func(p simPR, t time.Time, waiting, done map[string]int) string

// simulate walks the window's PRs in ready order and lets a policy pick one reviewer for each, with the cap.
// done counts each person's picks in the 28 days before t: the router's own load, not who actually reviewed.
func simulate(win []simPR, pick policy) []string {
	type slot struct {
		until time.Time
		who   string
	}
	type given struct {
		at  time.Time
		who string
	}
	var slots []slot
	var gave []given
	out := make([]string, len(win))
	for i, p := range win {
		t := p.Ready
		waiting, done := map[string]int{}, map[string]int{}
		kept := slots[:0]
		for _, s := range slots {
			if s.until.After(t) {
				kept = append(kept, s)
				waiting[s.who]++
			}
		}
		slots = kept
		for _, g := range gave {
			if !g.at.Before(t.Add(-LoadWindow)) {
				done[g.who]++
			}
		}
		if who := pick(p, t, waiting, done); who != "" {
			out[i] = who
			slots = append(slots, slot{t.Add(p.slot()), who})
			gave = append(gave, given{t, who})
		}
	}
	return out
}

func history(all []simPR, before time.Time) []HistoryPR {
	var out []HistoryPR
	for _, p := range all {
		if !p.Ready.Before(before) {
			break
		}
		out = append(out, HistoryPR{Repo: p.Repo, Number: p.Number, Author: p.Author, ReadyAt: p.Ready, MergedAt: p.Merged,
			Files: p.Files, Reviewers: p.Reviews})
	}
	return out
}

// fairShare is the router in route.go. Reviews done are the replay's own picks.
func fairShare(all []simPR) policy {
	return func(p simPR, t time.Time, waiting, done map[string]int) string {
		r := NewRouter(t, history(all, t))
		r.Reviewed = done
		picks, _ := pickTop(r.Rank(p.Repo, p.Author, p.Files, "standard", nil, nil), nil, waiting)
		if len(picks) == 0 {
			return ""
		}
		return picks[0].Login
	}
}

// affinity is the design's 11/03 router, kept here only to measure against: 3·author affinity + 1·path over
// merged PRs reviewed in the 90 days before t, people in the pool only, cap 4.
func affinity(all []simPR, pool map[string]bool) policy {
	return func(p simPR, t time.Time, waiting, done map[string]int) string {
		aff, path := map[string]float64{}, map[string]float64{}
		fs := map[string]bool{}
		for _, f := range p.Files {
			fs[f] = true
		}
		for _, h := range all {
			if !h.Ready.Before(t) {
				break
			}
			if t.Sub(h.Ready) > HistoryWindow || h.Merged.IsZero() {
				continue
			}
			decay := math.Exp(-float64(int(t.Sub(h.Ready).Hours()/24)) / HalfLifeDays)
			ov := 0.0
			if h.Repo == p.Repo && len(fs) > 0 {
				e := historyEntry{files: map[string]bool{}, dirs: map[string]bool{}}
				for _, f := range h.Files {
					e.files[f], e.dirs[dir(f)] = true, true
				}
				for f := range fs {
					if e.files[f] {
						ov++
					} else if strings.Contains(f, "/") && e.dirs[dir(f)] {
						ov += 0.5
					}
				}
				ov /= float64(len(fs))
			}
			for l := range h.Reviews {
				if l == p.Author {
					continue
				}
				if h.Author == p.Author {
					aff[l] += decay
				}
				if ov > 0 {
					path[l] += ov * decay
				}
			}
		}
		var ma, mp float64
		for _, v := range aff {
			ma = math.Max(ma, v)
		}
		for _, v := range path {
			mp = math.Max(mp, v)
		}
		type sc struct {
			l string
			s float64
		}
		var c []sc
		for l := range pool {
			if l == p.Author || (aff[l] == 0 && path[l] == 0) {
				continue
			}
			s := 0.0
			if ma > 0 {
				s += 3 * aff[l] / ma
			}
			if mp > 0 {
				s += path[l] / mp
			}
			c = append(c, sc{l, s})
		}
		sort.Slice(c, func(i, j int) bool {
			if c[i].s != c[j].s {
				return c[i].s > c[j].s
			}
			return c[i].l < c[j].l
		})
		for _, x := range c {
			if waiting[x.l] < RoutedCap {
				return x.l
			}
		}
		return ""
	}
}

type spread struct {
	n                          int
	gini, top5, top10, pairs20 float64
	over2x, zero               int
	giveTake, busiest          float64
	busiestLogin               string
}

// measure is the review-load table for one assignment of reviewers to the window's PRs, over the pool.
func measure(win []simPR, who []string, pool []string, weeks float64) spread {
	load, pairs, auth := map[string]int{}, map[string]int{}, map[string]int{}
	for i, p := range win {
		auth[p.Author]++
		if who[i] != "" {
			load[who[i]]++
			pairs[p.Author+"|"+who[i]]++
		}
	}
	var s spread
	for _, v := range load {
		s.n += v
	}
	var vals []float64
	for _, l := range pool {
		vals = append(vals, float64(load[l]))
	}
	sort.Float64s(vals)
	var acc, sum float64
	n := float64(len(vals))
	for i, x := range vals {
		acc += (2*float64(i) - n + 1) * x
		sum += x
	}
	s.gini = acc / (n * sum)
	var all []int
	for _, v := range load {
		all = append(all, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(all)))
	for i, v := range all {
		if i < 5 {
			s.top5 += float64(v) / float64(s.n)
		}
		if i < 10 {
			s.top10 += float64(v) / float64(s.n)
		}
	}
	var pv []int
	for _, v := range pairs {
		pv = append(pv, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(pv)))
	for i := 0; i < 20 && i < len(pv); i++ {
		s.pairs20 += float64(pv[i]) / float64(s.n)
	}
	even := float64(s.n) / n
	inBand, authors := 0, 0
	for _, l := range pool {
		if float64(load[l]) > 2*even {
			s.over2x++
		}
		if load[l] == 0 {
			s.zero++
		}
		if auth[l] > 0 {
			authors++
			if g := float64(load[l]) / float64(auth[l]); g >= 0.7 && g <= 1.5 {
				inBand++
			}
		}
		if float64(load[l])/weeks > s.busiest {
			s.busiest, s.busiestLogin = float64(load[l])/weeks, l
		}
	}
	s.giveTake = float64(inBand) / float64(authors)
	return s
}

func (s spread) row(name string) string {
	return fmt.Sprintf("| %s | %d | %.2f | %.0f%% | %.0f%% | %.0f%% | %.1f (%s) | %d | %.0f%% | %d |", name, s.n, s.gini,
		100*s.top5, 100*s.top10, 100*s.pairs20, s.busiest, s.busiestLogin, s.over2x, 100*s.giveTake, s.zero)
}

type replayResult struct {
	window                   int
	pool                     []string
	actual, affinity, router spread
}

// replay runs actual, the design's affinity router and the fair-share router over PRs ready in [lo, hi) in repos.
func replay(all []simPR, lo, hi time.Time, repos map[string]bool) replayResult {
	var win []simPR
	count := map[string]int{}
	for _, p := range all {
		if repos[p.Repo] && !p.Ready.Before(lo) && p.Ready.Before(hi) {
			win = append(win, p)
		}
		if repos[p.Repo] && !p.Ready.Before(hi.Add(-HistoryWindow)) && p.Ready.Before(hi) {
			for l := range p.Reviews {
				count[l]++
			}
		}
	}
	var res replayResult
	set := map[string]bool{}
	for l, c := range count {
		if c >= PoolMin {
			res.pool = append(res.pool, l)
			set[l] = true
		}
	}
	sort.Strings(res.pool)
	weeks := hi.Sub(lo).Hours() / 24 / 7
	actual := make([]string, len(win))
	for i, p := range win {
		actual[i] = p.first
	}
	var scoped []simPR
	for _, p := range all {
		if repos[p.Repo] {
			scoped = append(scoped, p)
		}
	}
	res.window = len(win)
	res.actual = measure(win, actual, res.pool, weeks)
	res.affinity = measure(win, simulate(win, affinity(scoped, set)), res.pool, weeks)
	res.router = measure(win, simulate(win, fairShare(scoped)), res.pool, weeks)
	return res
}

func (r replayResult) table() string {
	return strings.Join([]string{
		"| | PRs | Gini | top-5 | top-10 | top-20 pairs | busiest PRs/wk | above 2× even | give/take 0.7–1.5 | pool with 0 |",
		"|---|---|---|---|---|---|---|---|---|---|",
		r.actual.row("actual first reviewer"), r.affinity.row("design router (affinity, cap 4)"), r.router.row("fair-share router"),
	}, "\n")
}

// REVIEWS_REPLAY is the replay fixture (real PRs, so it never lives in this repo): PRs merged 2026-06-06..11-03 in
// three repos, read-only from GitHub. Bots and each PR's author are already removed from reviews; bridge PRs carry
// their real author.
func loadFixture(t *testing.T) []simPR {
	path := os.Getenv("REVIEWS_REPLAY")
	if path == "" {
		t.Skip("set REVIEWS_REPLAY to the replay fixture (replay.json)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []struct {
		Repo    string            `json:"repo"`
		Number  int               `json:"number"`
		Author  string            `json:"author"`
		Ready   time.Time         `json:"ready"`
		Merged  time.Time         `json:"merged"`
		Files   []string          `json:"files"`
		Reviews map[string]string `json:"reviews"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	var out []simPR
	for _, r := range rows {
		if r.Author == "" {
			continue
		}
		p := simPR{Repo: r.Repo, Number: r.Number, Author: r.Author, Ready: r.Ready, Merged: r.Merged, Files: r.Files, Reviews: map[string]time.Time{}}
		for l, s := range r.Reviews {
			ts, err := time.Parse(time.RFC3339, s)
			if err != nil {
				t.Fatal(err)
			}
			p.Reviews[l] = ts
		}
		p.finish()
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Ready.Before(out[j].Ready) })
	return out
}

// The fair-share router must keep spreading reviews at least as well as it measured when it was written.
func TestReplaySpreadsLoad(t *testing.T) {
	prs := loadFixture(t)
	repos := map[string]bool{} // every repo in the fixture
	for _, p := range prs {
		repos[p.Repo] = true
	}
	res := replay(prs, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), repos)
	t.Logf("fixture: %d PRs, pool %d\n%s", res.window, len(res.pool), res.table())
	if res.router.gini > fixtureGini || res.router.pairs20 > fixturePairs || res.router.gini >= res.actual.gini {
		t.Fatalf("routing spreads less than it did: Gini %.2f (ceiling %.2f, actual %.2f), top-20 pairs %.2f (ceiling %.2f)",
			res.router.gini, fixtureGini, res.actual.gini, res.router.pairs20, fixturePairs)
	}
}

// Measured on the fixture on 11/5 (Gini 0.35, top-20 pairs 42%; actual 0.56 and 67%). Lower them when routing improves.
const (
	fixtureGini  = 0.355
	fixturePairs = 0.505
)

// REPLAY_SEED points at history-seed.json to measure the policy repos, 9/1 to 10/28.
func TestReplaySeed(t *testing.T) {
	path := os.Getenv("REPLAY_SEED")
	if path == "" {
		t.Skip("set REPLAY_SEED to history-seed.json")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var seed struct {
		PRs []struct {
			Repo       string   `json:"repo"`
			Number     int      `json:"number"`
			Author     string   `json:"author"`
			AuthorKind string   `json:"author_kind"`
			ReadyAt    string   `json:"ready_at"`
			MergedAt   string   `json:"merged_at"`
			Draft      bool     `json:"draft"`
			Files      []string `json:"files"`
			Reviews    []struct {
				Reviewer     string `json:"reviewer"`
				ReviewerKind string `json:"reviewer_kind"`
				SubmittedAt  string `json:"submitted_at"`
			} `json:"reviews"`
		} `json:"prs"`
	}
	if err := json.Unmarshal(raw, &seed); err != nil {
		t.Fatal(err)
	}
	bots := map[string]bool{"coderabbitai": true, "copilot-pull-request-reviewer": true, "github-actions": true,
		"dependabot": true, "claude": true, "go-fix": true}
	for _, b := range strings.Split(os.Getenv("BOT_LOGINS")+","+os.Getenv("BRIDGE_APP_LOGIN"), ",") {
		if b = strings.TrimSpace(b); b != "" {
			bots[b] = true
		}
	}
	aliases := map[string]string{}
	for _, pair := range strings.Split(os.Getenv("LOGIN_ALIASES"), ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(pair), "="); ok {
			aliases[k] = v
		}
	}
	same := func(l string) string {
		if a, ok := aliases[l]; ok {
			return a
		}
		return l
	}
	var prs []simPR
	for _, p := range seed.PRs {
		if p.AuthorKind != "human" || bots[p.Author] || p.Draft || p.ReadyAt == "" || strings.HasSuffix(p.Repo, "/proposals") {
			continue
		}
		ready, _ := time.Parse(time.RFC3339, p.ReadyAt)
		merged, _ := time.Parse(time.RFC3339, p.MergedAt)
		sp := simPR{Repo: p.Repo, Number: p.Number, Author: same(p.Author), Ready: ready, Merged: merged, Files: p.Files,
			Reviews: map[string]time.Time{}}
		for _, r := range p.Reviews {
			l := same(r.Reviewer)
			at, _ := time.Parse(time.RFC3339, r.SubmittedAt)
			if r.ReviewerKind != "human" || bots[l] || l == sp.Author {
				continue
			}
			if old, ok := sp.Reviews[l]; !ok || at.Before(old) {
				sp.Reviews[l] = at
			}
		}
		sp.finish()
		prs = append(prs, sp)
	}
	sort.SliceStable(prs, func(i, j int) bool { return prs[i].Ready.Before(prs[j].Ready) })
	repos := map[string]bool{} // REPLAY_POLICY_REPOS, or every repo
	for _, r := range strings.Split(os.Getenv("REPLAY_POLICY_REPOS"), ",") {
		if r = strings.TrimSpace(r); r != "" {
			repos[r] = true
		}
	}
	if len(repos) == 0 {
		for _, p := range prs {
			repos[p.Repo] = true
		}
	}
	res := replay(prs, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC), repos)
	t.Logf("seed: %d PRs, pool %d\n%s", res.window, len(res.pool), res.table())
}

// pickTop is the old router's pick, kept for the replay and the ranking tests: up to two people from a ranking,
// skipping anyone with RoutedCap reviews waiting. The planner walks the whole ranking instead (walk.go).
func pickTop(ranked []Scored, exclude func(string) bool, load map[string]int) (picks []Scored, capped []string) {
	for _, c := range ranked {
		if len(picks) == 2 {
			break
		}
		if exclude != nil && exclude(c.Login) {
			continue
		}
		if load[c.Login] >= RoutedCap {
			capped = append(capped, c.Login)
			continue
		}
		picks = append(picks, c)
	}
	return picks, capped
}
