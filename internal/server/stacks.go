package server

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// prLife is when a PR was opened and closed or merged (zero: still open), GitHub's times from stats_prs.
type prLife struct{ created, closed time.Time }

// overlaps is whether a PR that lived as a and one that lived as b were ever open together. Unknown times overlap.
func (a prLife) overlaps(b prLife) bool {
	if a.created.IsZero() || b.created.IsZero() {
		return true
	}
	return (a.closed.IsZero() || !a.closed.Before(b.created)) && (b.closed.IsZero() || !b.closed.Before(a.created))
}

// nagStacks is the stacks among refs: PR B is stacked on PR A when B's base branch is A's head branch in
// the same repo and the two were open at the same time (a head branch name reused after A closed isn't A), chained
// transitively. B's base is the first non-default base it was seen with (stack_base), which survives GitHub
// retargeting B to main when A merges. A PR's stack is the layers below it and the layers above it, not a sibling:
// two PRs on the same base (a long-lived or shared branch with several PRs on it)
// are each on that branch's PR, not on each other. A head branch reused by several PRs open together links to each;
// a cycle stops where it started. It returns, for each PR with a layer below or above, an id ("stack:owner/repo#N")
// and that id's PRs (the PR itself and its layers), oldest number first. A PR on its own is in no stack.
func nagStacks(refs []db.PRRefs, life map[string]prLife) (map[string]string, map[string][]string) {
	key := func(r db.PRRefs) string { return fmt.Sprintf("%s#%d", r.Repo, r.Number) }
	heads := map[string][]string{} // repo + "\x00" + head -> PR keys
	for _, r := range refs {
		if r.Head != "" {
			hk := r.Repo + "\x00" + r.Head
			heads[hk] = append(heads[hk], key(r))
		}
	}
	below, above := map[string][]string{}, map[string][]string{}
	for _, r := range refs {
		if r.StackBase == "" {
			continue
		}
		k := key(r)
		for _, a := range heads[r.Repo+"\x00"+r.StackBase] {
			if a != k && life[k].overlaps(life[a]) && !slices.Contains(below[k], a) {
				below[k] = append(below[k], a)
				above[a] = append(above[a], k)
			}
		}
	}
	walk := func(from string, next map[string][]string, seen map[string]bool) {
		todo := []string{from}
		for len(todo) > 0 {
			k := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			for _, n := range next[k] {
				if !seen[n] {
					seen[n] = true
					todo = append(todo, n)
				}
			}
		}
	}
	number := map[string]int{}
	for _, r := range refs {
		number[key(r)] = r.Number
	}
	stackOf, keys := map[string]string{}, map[string][]string{}
	for _, r := range refs {
		k := key(r)
		if len(below[k]) == 0 && len(above[k]) == 0 {
			continue
		}
		seen := map[string]bool{k: true}
		walk(k, below, seen)
		walk(k, above, seen)
		ms := make([]string, 0, len(seen))
		for m := range seen {
			ms = append(ms, m)
		}
		sort.Slice(ms, func(i, j int) bool {
			if number[ms[i]] != number[ms[j]] {
				return number[ms[i]] < number[ms[j]]
			}
			return ms[i] < ms[j]
		})
		id := "stack:" + k
		stackOf[k], keys[id] = id, ms
	}
	return stackOf, keys
}

// earlierReviews is, per open PR of the plan, the reviews that make someone an earlier reviewer of it
// (nag.Earlier): an approval, changes requested or a comment review (with a body or inline comments) by a
// human who isn't that PR's author, on another PR of the same batch (its ticket or #reviews group, open, merged or
// closed, as nagSizes groups them) or the same stack (pr_refs), in HistoryWindow. A PR in both counts as the stack.
// It also returns the policy repos' stacks for the planner's listings.
func (s *Server) earlierReviews(now time.Time, plan []nag.PlanPR, sizes *nagSizes, extra ...string) (map[string][]nag.Earlier, map[string]string, map[string][]string, error) {
	// The repos whose stacks and history count: the policy repos, plus extra, the repos of the team rotations' PRs
	// (a stack posted in a team channel is a stack too).
	inScope := func(repo string) bool { return s.inPolicy(repo) || slices.Contains(extra, repo) }
	refs, err := s.store.ListPRRefs()
	if err != nil {
		return nil, nil, nil, err
	}
	var policy []db.PRRefs
	for _, r := range refs {
		if inScope(r.Repo) {
			policy = append(policy, r)
		}
	}
	lifeRows, err := s.store.ListStatsPRs(now.Add(-nag.HistoryWindow).UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, nil, err
	}
	life := map[string]prLife{}
	for _, p := range lifeRows {
		closed := parseTime(p.ClosedAt)
		if c := parseTime(p.MergedAt); closed.IsZero() || (!c.IsZero() && c.Before(closed)) {
			closed = c
		}
		life[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = prLife{created: parseTime(p.CreatedAt), closed: closed}
	}
	stackOf, stackKeys := nagStacks(policy, life)

	lo := now.Add(-nag.HistoryWindow)
	reviews := map[string][]nag.Earlier{} // PR key -> its qualifying reviews, latest per person
	add := func(pk, author, login, state string, commented bool, at time.Time) {
		login = stats.Canonical(login)
		if login == "" || login == stats.Canonical(author) || at.IsZero() || at.Before(lo) || at.After(now) ||
			reviewsync.ReviewerKind(login, "") != "human" {
			return
		}
		if state != "APPROVED" && state != "CHANGES_REQUESTED" && !(state == "COMMENTED" && commented) {
			return
		}
		for i, e := range reviews[pk] {
			if e.Login == login {
				if at.After(e.At) {
					reviews[pk][i].State, reviews[pk][i].At = state, at
				}
				return
			}
		}
		reviews[pk] = append(reviews[pk], nag.Earlier{Login: login, PR: pk, State: state, At: at})
	}
	rows := lifeRows
	batchKeys := map[string][]string{} // group -> its PRs, stored or open
	seen := map[string]bool{}
	member := func(pk string) {
		if seen[pk] {
			return
		}
		seen[pk] = true
		if sizes != nil {
			if g := sizes.group[pk]; g != "" {
				batchKeys[batchBase(g)] = append(batchKeys[batchBase(g)], pk)
			}
		}
	}
	for _, p := range rows {
		if !inScope(p.Repo) {
			continue
		}
		pk := fmt.Sprintf("%s#%d", p.Repo, p.Number)
		member(pk)
		for _, r := range p.Reviews {
			if r.ReviewerKind == "human" {
				add(pk, p.Author, r.Reviewer, r.State, r.Commented, parseTime(r.SubmittedAt))
			}
		}
	}
	for _, pp := range plan {
		pk := fmt.Sprintf("%s#%d", pp.Repo, pp.Number)
		member(pk)
		for _, r := range pp.Facts.Reviews { // the court's reviews: COMMENTED here is already a comment review
			add(pk, pp.Facts.Author, r.Login, r.State, true, r.At)
		}
	}

	out := map[string][]nag.Earlier{}
	for _, pp := range plan {
		pk := fmt.Sprintf("%s#%d", pp.Repo, pp.Number)
		via := map[string]string{}
		if sizes != nil {
			if g := sizes.group[pk]; g != "" {
				for _, k := range batchKeys[batchBase(g)] {
					via[k] = "batch"
				}
			}
		}
		if sid := stackOf[pk]; sid != "" {
			for _, k := range stackKeys[sid] {
				via[k] = "stack"
			}
		}
		delete(via, pk)
		var es []nag.Earlier
		for _, k := range sortedKeys(via) {
			for _, e := range reviews[k] {
				e.Via = via[k]
				es = append(es, e)
			}
		}
		if len(es) > 0 {
			out[pk] = es
		}
	}
	return out, stackOf, stackKeys, nil
}

// batchBase is a review group's ticket or message group without a team rotation's "@<team>" ("XYZ-820@platform" ->
// "XYZ-820"): merged history is grouped by ticket alone, so a rotation batch's closed PRs are found under it.
func batchBase(g string) string {
	if i := strings.LastIndexByte(g, '@'); i > 0 {
		return g[:i]
	}
	return g
}
