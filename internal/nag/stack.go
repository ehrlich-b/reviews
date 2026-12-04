package nag

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Stacks and earlier layers: "if a person is posting stacked PRs
// incrementally, ... assign it to someone who has already reviewed an earlier PR in the stack."
//
// An earlier reviewer of a PR is a human non-author with a review that counts (an approval, changes requested or a
// comment review) on another PR of the same batch (its ticket group or #reviews message group) or the
// same stack, open, merged or closed, within HistoryWindow; or someone a digest listed (or this plan just routed)
// another PR of the same stack, so a stack routed the same day goes to one person. PR B is stacked on PR A when B's
// base branch is A's head branch in the same repo, chained transitively; the server works out both from pr_refs
// (migration 021) and stats_reviews, and the planner adds the listings.
//
// Earlier reviewers go first in routeChain, after whoever already holds the batch and ahead of the fair-share band:
// the most recent review first, then the most recently listed. The over-target guard doesn't apply to them; the cap
// does (it is new work), as do away, struck, "not me", the author exclusion and no queue-jumping. An explicit GitHub
// request or a changes- or comment-addressed re-review is a named chain and never reaches routeChain; an ask is
// additive and still goes to whoever was asked. A miss moves it on as usual.

// Earlier is one person's standing as an earlier reviewer of a PR: the PR of its batch or stack they reviewed
// (State set) or were listed (State "").
type Earlier struct {
	Login string
	PR    string    // "owner/repo#123"
	State string    // APPROVED, CHANGES_REQUESTED or COMMENTED; "" for a digest listing
	At    time.Time // the review, or the listing's day
	Via   string    // "stack" or "batch"
}

// earlierPick is an earlier reviewer as a routing chain carries them: why they come first for /nag, and the DM's
// short parenthetical.
type earlierPick struct {
	Earlier
	why, note string
}

// stackOf is the stack id of pk, or "".
func (p *Planner) stackOf(pk string) string { return p.StackOf[pk] }

// earlierFor is the earlier reviewers of the PRs ms, in the order they go first: reviewers by their most recent
// review, then people listed by their most recent listing; nobody exclude rules out, nobody twice, and only people
// eligible allows (routeChain: the pool; a team rotation: the team's DM-able members). A review on one of ms's own PRs
// isn't an earlier layer: those are the court's (re-reviews, changes requested).
func (p *Planner) earlierFor(ms []courtPR, exclude, eligible func(string) bool) []earlierPick {
	own := map[string]bool{}
	for _, m := range ms {
		own[m.key()] = true
	}
	best := map[string]Earlier{}
	consider := func(e Earlier) {
		if e.Login == "" || own[e.PR] || exclude(e.Login) || !eligible(e.Login) {
			return // someone no longer in the pool (PoolMin reviews in LoadWindow) isn't routed, earlier reviewer or not
		}
		cur, ok := best[e.Login]
		reviewed, curReviewed := e.State != "", ok && cur.State != ""
		switch {
		case !ok, reviewed && !curReviewed, reviewed == curReviewed && e.At.After(cur.At):
			best[e.Login] = e
		}
	}
	for _, m := range ms {
		for _, e := range p.EarlierReviews[m.key()] {
			consider(e)
		}
	}
	// Listed for another PR of the same stack, so a stack routed the same day goes to one person: by a digest earlier
	// today in their zone, or by this plan, or on an earlier day for a PR they acked. A listing on an earlier day they
	// let pass without acting is a miss, not a reason to send them more of the stack .
	for _, sid := range p.stacksOf(ms) {
		for _, k := range p.StackKeys[sid] {
			if own[k] {
				continue
			}
			for _, l := range p.listedBy()[k] {
				days := p.Listings[k+"|"+l]
				if len(days) == 0 || p.NotMe[k+"|"+l] {
					continue // declined that PR: it isn't theirs, so it says nothing about this one
				}
				d := slices.Max(days)
				if _, acked := p.Acked[k+"|"+l]; d != p.today(l) && !acked {
					continue
				}
				at, err := time.ParseInLocation("2006-01-02", d, p.loc(l))
				if err == nil {
					consider(Earlier{Login: l, PR: k, At: at, Via: "stack"})
				}
			}
		}
		for _, k := range p.StackKeys[sid] {
			if own[k] {
				continue
			}
			for _, pick := range p.stackPicks[k] {
				consider(pick)
			}
		}
	}
	out := make([]earlierPick, 0, len(best))
	for _, e := range best {
		out = append(out, earlierPick{Earlier: e, why: earlierWhy(e), note: earlierNote(e)})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.State != "") != (b.State != "") {
			return a.State != ""
		}
		if !a.At.Equal(b.At) {
			return a.At.After(b.At)
		}
		return a.Login < b.Login
	})
	return out
}

// listedBy is, per PR key, who a digest listed it to (Listings), built once per plan.
func (p *Planner) listedBy() map[string][]string {
	if p.listed == nil {
		p.listed = map[string][]string{}
		for key := range p.Listings {
			if pk, l, ok := strings.Cut(key, "|"); ok {
				p.listed[pk] = append(p.listed[pk], l)
			}
		}
		for _, ls := range p.listed {
			sort.Strings(ls)
		}
	}
	return p.listed
}

// stacksOf is the stack ids of ms's PRs, sorted.
func (p *Planner) stacksOf(ms []courtPR) []string {
	var out []string
	for _, m := range ms {
		if sid := p.stackOf(m.key()); sid != "" && !slices.Contains(out, sid) {
			out = append(out, sid)
		}
	}
	sort.Strings(out)
	return out
}

// notePicked records that this plan routed ms to login, so the rest of a stack routed the same day follows them. It is
// kept per PR: earlierFor reads the picks of the PRs related to the one being routed (StackKeys).
func (p *Planner) notePicked(ms []courtPR, login string) {
	if p.stackPicks == nil {
		p.stackPicks = map[string][]Earlier{}
	}
	for _, m := range ms {
		if p.stackOf(m.key()) != "" {
			p.stackPicks[m.key()] = append(p.stackPicks[m.key()], Earlier{Login: login, PR: m.key(), At: p.Now, Via: "stack"})
		}
	}
}

func shortKey(pk string) string {
	repo, n, ok := strings.Cut(pk, "#")
	if !ok {
		return pk
	}
	return shortName(repo) + "#" + n
}

var reviewVerb = map[string]string{"APPROVED": "approved", "CHANGES_REQUESTED": "requested changes on", "COMMENTED": "left a comment review on"}

// earlierWhy is /nag's why: which earlier PR and review put them first.
func earlierWhy(e Earlier) string {
	where := "same " + e.Via
	if e.State == "" {
		return fmt.Sprintf("earlier reviewer: listed %s %s (%s)", shortKey(e.PR), e.At.Format("Mon Jan 2"), where)
	}
	return fmt.Sprintf("earlier reviewer: %s %s %s (%s)", reviewVerb[e.State], shortKey(e.PR), e.At.Format("Mon Jan 2"), where)
}

// earlierNote is the DM's parenthetical: the earlier PR, no scores and no other names.
func earlierNote(e Earlier) string {
	if e.State == "" {
		return fmt.Sprintf("%s in this %s is yours too", shortKey(e.PR), e.Via)
	}
	return fmt.Sprintf("you reviewed %s in this %s", shortKey(e.PR), e.Via)
}

// earliersFirst puts ms's earlier reviewers ahead of everyone else in ranked, adding those the ranking left out (not
// qualified) as long as they are in the pool and exclude doesn't rule them out. held is how many of ranked lead as
// people a digest has listed the batch to (first: the day each was first listed it). Who a batch goes to, highest
// first: an explicit request or ask (named chains, before routeChain), an acker (walk), the earlier
// stack reviewer, a batch held from an earlier day, teammates, everyone else. So the earlier reviewers go ahead of
// someone who holds it from an earlier day, but after anyone a digest already listed it to today (a DM sent today
// isn't contradicted by the next tick) and after whoever missed it (skipped by the walk, they still hear it moved on).
func (p *Planner) earliersFirst(ms []courtPR, ranked []Scored, held int, first map[string]string, exclude func(string) bool) ([]Scored, map[string]earlierPick) {
	picks := p.earlierFor(ms, exclude, func(l string) bool { return p.Router == nil || p.Router.InPool(l) })
	if len(picks) == 0 {
		return ranked, nil
	}
	byLogin := map[string]earlierPick{}
	at := map[string]int{}
	for i, s := range ranked {
		at[s.Login] = i
	}
	var out, holders []Scored
	inOut := map[string]bool{}
	for _, s := range ranked[:held] {
		if first[s.Login] == p.today(s.Login) || p.missedAll(ms, s.Login) {
			out = append(out, s)
			inOut[s.Login] = true
		} else {
			holders = append(holders, s) // held from an earlier day: after the earlier reviewers
		}
	}
	for _, pk := range picks {
		byLogin[pk.Login] = pk
		if inOut[pk.Login] {
			continue // a digest listed it to them today: keeps their place, and the exemption
		}
		inOut[pk.Login] = true
		if i, ok := at[pk.Login]; ok {
			out = append(out, ranked[i])
			continue
		}
		s := Scored{Login: pk.Login}
		if p.Router != nil {
			s.Target, s.Done = p.Router.Target(pk.Login), float64(p.Router.Reviewed[pk.Login]+p.Handed[pk.Login])
		}
		s.Owes = s.Target - s.Done
		s.Score = s.Owes
		out = append(out, s)
	}
	for _, s := range holders {
		if !inOut[s.Login] {
			out = append(out, s)
			inOut[s.Login] = true
		}
	}
	for _, s := range ranked[held:] {
		if !inOut[s.Login] {
			out = append(out, s)
		}
	}
	return out, byLogin
}
