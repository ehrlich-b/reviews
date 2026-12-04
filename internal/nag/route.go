package nag

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/stats"
)

// Fair-share routing: the person picked is whoever owes the most reviews against the even share, among the people
// who know the repo. What someone authors doesn't change what they owe: slicing PRs smaller isn't
// a reason to review more or less. The design's affinity router predicted who
// already reviews and concentrated the load further (in replay).
const (
	HistoryWindow = 90 * 24 * time.Hour // who is qualified, who is in the pool, path familiarity
	LoadWindow    = 28 * 24 * time.Hour // target and reviews done
	QualifyMin    = 3                   // reviews in a repo, or merged PRs authored there, to be qualified in it
	PoolMin       = 3                   // reviews across the policy repos to be in the overall pool
	MinQualified  = 2                   // fewer qualified people than this falls back to the overall pool
	PathBonus     = 0.5                 // added per unit of normalized path familiarity
	HighPathFloor = 0.2                 // High tier: candidates at or above this path familiarity sort first
	HalfLifeDays  = 45.0                // path familiarity decays as exp(-age/45)
	RoutedCap     = 4                   // units newly routed per person per local day; sticky PRs and re-reviews don't count
	AuthorWeight  = 1.0                 // path familiarity from a merged PR someone wrote, against 1 for one they reviewed
)

// OverTargetRatio is the over-target guard, beside RoutedCap: someone who has done at least this many
// times their target in LoadWindow is not routed a batch while anyone else can take it. Like the cap, it never
// applies to an explicit request, a PR back with whoever requested changes, a batch someone acked or one they hold
// from an earlier day.
const OverTargetRatio = 1.5

// HistoryPR is a PR with its human reviewers: the router's evidence. Open and unmerged PRs count toward load;
// only merged ones count toward path familiarity and merged-author qualification.
type HistoryPR struct {
	Repo      string
	Number    int
	Author    string
	ReadyAt   time.Time // when it started needing review; zero means MergedAt
	MergedAt  time.Time // zero when not merged
	Files     []string
	Reviewers map[string]time.Time // first review per reviewer
	// Group is the PR's review group (its ticket, or the #reviews message it shares with others); empty: on its own.
	// Lines is its changed lines without generated files. Together they make the units the load counts.
	Group string
	Lines int
}

// unitKey is the review group a history PR counts in.
func (h HistoryPR) unitKey() string {
	if h.Group != "" {
		return "group:" + h.Group
	}
	return fmt.Sprintf("%s#%d", h.Repo, h.Number)
}

func (h HistoryPR) ready() time.Time {
	if h.ReadyAt.IsZero() {
		return h.MergedAt
	}
	return h.ReadyAt
}

type historyEntry struct {
	HistoryPR
	people            map[string]float64 // who knows its files, and how much: AuthorWeight for its author, 1 per reviewer
	files, dirs, top2 map[string]bool
}

// Router ranks candidate reviewers for a PR by what they owe.
type Router struct {
	now     time.Time
	history []historyEntry // merged PRs in HistoryWindow with a review or a known author, for path familiarity

	// The load is counted in units (Units): a review group once, weighed by its size.
	Needing  int            // units of the groups that started needing review in LoadWindow
	Authored map[string]int // of those, per author: shown on /nag, not part of anyone's target
	Reviewed map[string]int // units reviewed in LoadWindow, per reviewer: each group they reviewed once, sized by the lines they reviewed in it
	Reviews  map[string]int // PRs reviewed in HistoryWindow, per reviewer: the pool and qualification
	Boosts   []Boost        // NAG_BOOSTS
	pool     map[string]bool
	repoRev  map[string]map[string]int // repo -> login -> PRs reviewed in HistoryWindow
	repoAuth map[string]map[string]int // repo -> login -> PRs merged in HistoryWindow
	teamsOf  map[string][]string       // login -> the admin teams they're on, NAG_TEAMS_OFF left out, sorted (SetTeams)
	members  map[string][]string       // team -> its members, NAG_TEAMS_OFF left out
}

// SetTeams gives the router the admin roster (teams on /admin: name -> members, logins canonical), read each plan,
// less the teams NAG_TEAMS_OFF names (off: lower-cased names). Teammates first: a pool member who
// shares a team with an author of the batch is a candidate even unqualified in the repo, and ranks before everyone
// else; an author on no team, or only on off teams, routes as before.
func (r *Router) SetTeams(teams map[string][]string, off map[string]bool) {
	r.teamsOf, r.members = map[string][]string{}, map[string][]string{}
	for t, ms := range teams {
		if off[strings.ToLower(strings.TrimSpace(t))] {
			continue
		}
		r.members[t] = slices.Clone(ms)
		for _, l := range ms {
			if !slices.Contains(r.teamsOf[l], t) {
				r.teamsOf[l] = append(r.teamsOf[l], t)
			}
		}
	}
	for l := range r.teamsOf {
		sort.Strings(r.teamsOf[l])
	}
}

// AuthorTeams is the (on) teams of any of these authors, sorted.
func (r *Router) AuthorTeams(authors []string) []string {
	var out []string
	for _, a := range authors {
		for _, t := range r.teamsOf[a] {
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

// TeamMembers is a team's members (an on team), as SetTeams has them.
func (r *Router) TeamMembers(team string) []string { return r.members[team] }

// Teammate is the team(s) login shares with any of these authors, joined with ", ", or "" when none: not counting
// NAG_TEAMS_OFF's teams, and never an author themself.
func (r *Router) Teammate(authors []string, login string) string {
	if slices.Contains(authors, login) {
		return ""
	}
	var shared []string
	for _, t := range r.AuthorTeams(authors) {
		if slices.Contains(r.teamsOf[login], t) {
			shared = append(shared, t)
		}
	}
	return strings.Join(shared, ", ")
}

// NewRouter reads the window before now. Callers pass humans only, author excluded from each PR's reviewers.
func NewRouter(now time.Time, history []HistoryPR) *Router {
	r := &Router{now: now, Authored: map[string]int{}, Reviewed: map[string]int{}, Reviews: map[string]int{},
		pool: map[string]bool{}, repoRev: map[string]map[string]int{}, repoAuth: map[string]map[string]int{}}
	lo, lo28 := now.Add(-HistoryWindow), now.Add(-LoadWindow)
	in := func(t, from time.Time) bool { return !t.IsZero() && !t.Before(from) && t.Before(now) }
	needLines := map[string]int{}            // group -> lines of its PRs that started needing review in LoadWindow
	authored := map[string]map[string]bool{} // author -> those groups
	revLines := map[string]map[string]int{}  // reviewer -> group -> lines of its PRs they reviewed in LoadWindow
	for _, h := range history {
		g := h.unitKey()
		if in(h.ready(), lo28) {
			needLines[g] += h.Lines
			if h.Author != "" {
				if authored[h.Author] == nil {
					authored[h.Author] = map[string]bool{}
				}
				authored[h.Author][g] = true
			}
		}
		if h.Author != "" && in(h.MergedAt, lo) {
			bump(r.repoAuth, h.Repo, h.Author)
		}
		recent := map[string]time.Time{}
		for l, at := range h.Reviewers {
			if l == h.Author || !in(at, lo) {
				continue
			}
			recent[l] = at
			r.Reviews[l]++
			bump(r.repoRev, h.Repo, l)
			if !at.Before(lo28) {
				if revLines[l] == nil {
					revLines[l] = map[string]int{}
				}
				revLines[l][g] += h.Lines
			}
		}
		// Path familiarity: whoever wrote a merged PR knows its files at least as well as whoever reviewed it.
		// Generated files say nothing about who knows the code.
		if !in(h.MergedAt, lo) || (len(recent) == 0 && h.Author == "") {
			continue
		}
		h.Reviewers = recent
		e := historyEntry{HistoryPR: h, people: map[string]float64{}, files: map[string]bool{}, dirs: map[string]bool{}, top2: map[string]bool{}}
		for l := range recent {
			e.people[l] = 1
		}
		if h.Author != "" {
			e.people[h.Author] = max(e.people[h.Author], AuthorWeight)
		}
		for _, f := range h.Files {
			if stats.Generated(f) {
				continue
			}
			e.files[f] = true
			e.dirs[dir(f)] = true
			e.top2[prefix(f, 2)] = true
		}
		if len(e.files) > 0 {
			r.history = append(r.history, e)
		}
	}
	for _, lines := range needLines {
		r.Needing += Units(lines)
	}
	for a, gs := range authored {
		for g := range gs {
			r.Authored[a] += Units(needLines[g])
		}
	}
	for l, gs := range revLines {
		for _, lines := range gs {
			r.Reviewed[l] += Units(lines)
		}
	}
	for l, n := range r.Reviews {
		if n >= PoolMin {
			r.pool[l] = true
		}
	}
	return r
}

func bump(m map[string]map[string]int, repo, login string) {
	if m[repo] == nil {
		m[repo] = map[string]int{}
	}
	m[repo][login]++
}

// Strike takes struck people out of the pool before anything is computed from it: pool size, even share and
// every target leave them out.
func (r *Router) Strike(struck func(string) bool) {
	for l := range r.pool {
		if struck(l) {
			delete(r.pool, l)
		}
	}
}

// Pool is everyone with PoolMin reviews across the policy repos in HistoryWindow, sorted.
func (r *Router) Pool() []string {
	var out []string
	for l := range r.pool {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// InPool reports whether login is in the overall pool.
func (r *Router) InPool(login string) bool { return r.pool[login] }

// Even is the even share: units that needed review in LoadWindow over the pool's size.
func (r *Router) Even() float64 {
	if len(r.pool) == 0 {
		return float64(r.Needing)
	}
	return float64(r.Needing) / float64(len(r.pool))
}

// Target is how many units of review login should have done in LoadWindow: the even share, whatever they authored.
func (r *Router) Target(login string) float64 { return r.Even() }

// OverTarget reports whether login has done at least OverTargetRatio times their target in LoadWindow: the guard.
func (r *Router) OverTarget(login string) bool {
	t := r.Target(login)
	return t > 0 && float64(r.Reviewed[login]) >= OverTargetRatio*t
}

// Qualified reports whether login has QualifyMin reviews or merged authored PRs in repo in HistoryWindow.
func (r *Router) Qualified(repo, login string) bool {
	return r.repoRev[repo][login] >= QualifyMin || r.repoAuth[repo][login] >= QualifyMin
}

// QualifiedRepos lists the repos login is qualified in, sorted.
func (r *Router) QualifiedRepos(login string) []string {
	seen := map[string]bool{}
	for repo := range r.repoRev {
		if r.Qualified(repo, login) {
			seen[repo] = true
		}
	}
	for repo := range r.repoAuth {
		if r.Qualified(repo, login) {
			seen[repo] = true
		}
	}
	var out []string
	for repo := range seen {
		out = append(out, repo)
	}
	sort.Strings(out)
	return out
}

// People is everyone the router knows: the pool and anyone qualified in a repo, sorted.
func (r *Router) People() []string {
	seen := map[string]bool{}
	for l := range r.pool {
		seen[l] = true
	}
	for _, m := range []map[string]map[string]int{r.repoRev, r.repoAuth} {
		for repo, ls := range m {
			for l := range ls {
				if r.Qualified(repo, l) {
					seen[l] = true
				}
			}
		}
	}
	var out []string
	for l := range seen {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

func dir(path string) string {
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		return path[:i]
	}
	return ""
}

func prefix(path string, n int) string {
	parts := strings.Split(path, "/")
	if len(parts) > n {
		parts = parts[:n]
	}
	return strings.Join(parts, "/")
}

// overlap scores how familiar a history PR's files make someone with these files: same file 1, same directory
// 0.5, same top two directories 0.25, averaged over the PR's files.
func (h historyEntry) overlap(files []string) float64 {
	if len(files) == 0 || len(h.files) == 0 {
		return 0
	}
	var total float64
	for _, f := range files {
		switch {
		case h.files[f]:
			total += 1
		case h.dirs[dir(f)]:
			total += 0.5
		case h.top2[prefix(f, 2)]:
			total += 0.25
		}
	}
	return total / float64(len(files))
}

// Scored is a candidate and the numbers behind the pick, kept so the plan can say why.
type Scored struct {
	Login    string
	Score    float64 // Owes + PathBonus×Path
	Owes     float64 // Target − Done, in units
	Target   float64
	Done     float64 // units reviewed in LoadWindow plus what this plan already handed them
	Path     float64 // familiarity with these files among the candidates (0-1), plus any boost
	Boost    Applied // the NAG_BOOSTS part of Path
	Fallback bool    // fewer than MinQualified were qualified in the repo; candidates came from the overall pool
	Team     string  // the team(s) they share with an author of the batch: a teammate, ranked first (SetTeams)
}

// RoutePR is one PR of what's being routed, as the router ranks it.
type RoutePR struct {
	Repo, Author, Tier string
	Files              []string
}

// Rank orders the candidates for one PR: RankGroup of that PR alone, with no boosts.
func (r *Router) Rank(repo, author string, files []string, tier string, exclude func(string) bool, handed map[string]int) []Scored {
	return r.RankGroup([]RoutePR{{Repo: repo, Author: author, Tier: tier, Files: files}}, nil, exclude, handed)
}

// familiarity is each person's raw path familiarity with files in repo: per merged PR in the window, how much its
// files overlap these (overlap), decayed by its age, times their part in it (wrote or reviewed it). Generated files
// count on neither side.
func (r *Router) familiarity(repo string, files []string) map[string]float64 {
	var own []string
	for _, f := range files {
		if !stats.Generated(f) {
			own = append(own, f)
		}
	}
	path := map[string]float64{}
	for _, h := range r.history {
		if h.Repo != repo {
			continue
		}
		ov := h.overlap(own)
		if ov == 0 {
			continue
		}
		decay := math.Exp(-r.now.Sub(h.MergedAt).Hours() / 24 / HalfLifeDays)
		for l, w := range h.people {
			path[l] += w * ov * decay
		}
	}
	return path
}

// RankGroup orders the pool's people qualified in the PRs' repos, or the whole pool when fewer than MinQualified are
// qualified in one of them, never an author or anyone excluded. Path is the PRs' summed familiarity, as a share of
// the most familiar candidate's, plus the boosts that apply. Fair share first: everyone under target
// (Owes ≥ 0) sorts before everyone over it. Within each of those two bands, for High tier (any PR High), candidates
// with Path ≥ HighPathFloor sort first; then, for a group, whoever is qualified in the most of its repos; then the
// score (what they owe, plus a small path bonus). Teammates first, with the guard and cap:
// a pool member sharing an admin team (not NAG_TEAMS_OFF) with an author is a candidate even unqualified in the
// repo, and every teammate sorts before everyone else, ahead of the fair-share band; inside the teammates and inside
// everyone else the order above is unchanged, and everyone else is exactly who it was. handed counts the units this plan has already routed to each
// person. Boosts, familiarity and qualification only order the qualified within a band: they never add a candidate,
// never put someone over target ahead of someone under it, and the cap, the over-target guard and away apply after.
func (r *Router) RankGroup(prs []RoutePR, boosts map[string]Applied, exclude func(string) bool, handed map[string]int) []Scored {
	return r.rank(prs, boosts, exclude, handed, false)
}

// RankPool is RankGroup over the whole overall pool, as when too few are qualified: the over-target guard's
// fallback when everyone qualified left is over target.
func (r *Router) RankPool(prs []RoutePR, boosts map[string]Applied, exclude func(string) bool, handed map[string]int) []Scored {
	return r.rank(prs, boosts, exclude, handed, true)
}

func (r *Router) rank(prs []RoutePR, boosts map[string]Applied, exclude func(string) bool, handed map[string]int, wholePool bool) []Scored {
	authors := map[string]bool{}
	repos := map[string]bool{}
	high := false
	for _, p := range prs {
		authors[p.Author] = true
		repos[p.Repo] = true
		high = high || p.Tier == "high"
	}
	ok := func(l string) bool { return !authors[l] && (exclude == nil || !exclude(l)) }
	cands := map[string]bool{}
	fallback := false
	for repo := range repos {
		here := map[string]bool{}
		for _, m := range []map[string]int{r.repoRev[repo], r.repoAuth[repo]} {
			for l := range m {
				if r.Qualified(repo, l) && r.pool[l] && ok(l) {
					here[l], cands[l] = true, true
				}
			}
		}
		if len(here) < MinQualified {
			fallback = true
		}
	}
	fallback = fallback || wholePool
	if fallback {
		for l := range r.pool {
			if ok(l) {
				cands[l] = true
			}
		}
	}
	// Teammates: in the pool, not an author, not excluded; qualified or not (team context outranks repo history).
	var authorList []string
	for a := range authors {
		authorList = append(authorList, a)
	}
	sort.Strings(authorList)
	mates := map[string]string{}
	if len(r.AuthorTeams(authorList)) > 0 {
		for l := range r.pool {
			if t := r.Teammate(authorList, l); t != "" && ok(l) {
				mates[l] = t
			}
		}
	}

	path := map[string]float64{}
	for _, p := range prs {
		for l, v := range r.familiarity(p.Repo, p.Files) {
			if cands[l] || mates[l] != "" {
				path[l] += v
			}
		}
	}
	// The share is of the most familiar of today's candidates, so everyone else's order is exactly today's; a
	// teammate who wouldn't have been a candidate counts at most 1.
	var maxPath float64
	for l, v := range path {
		if cands[l] {
			maxPath = math.Max(maxPath, v)
		}
	}
	for l := range mates {
		cands[l] = true
	}

	qual := map[string]int{}
	out := make([]Scored, 0, len(cands))
	for l := range cands {
		for repo := range repos {
			if r.Qualified(repo, l) {
				qual[l]++
			}
		}
		s := Scored{Login: l, Target: r.Target(l), Done: float64(r.Reviewed[l] + handed[l]), Fallback: fallback, Team: mates[l]}
		if maxPath > 0 {
			s.Path = math.Min(1, path[l]/maxPath)
		}
		s.Boost = boosts[l]
		s.Path += s.Boost.Value
		s.Owes = s.Target - s.Done
		s.Score = s.Owes + PathBonus*s.Path
		out = append(out, s)
	}
	group := len(prs) > 1
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Team != "") != (b.Team != "") {
			return a.Team != "" // teammates first, ahead of the fair-share band
		}
		if (a.Owes >= 0) != (b.Owes >= 0) {
			return a.Owes >= 0 // fair share first: familiarity and qualification never lift someone over target
		}
		if high && (a.Path >= HighPathFloor) != (b.Path >= HighPathFloor) {
			return a.Path >= HighPathFloor
		}
		if group && qual[a.Login] != qual[b.Login] {
			return qual[a.Login] > qual[b.Login]
		}
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return a.Login < b.Login
	})
	return out
}
