package nag

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Rotation is a team's review rotation as one plan sees it (NAG_TEAM_CHANNELS): a
// separate rotation for the team's own PRs. A PR first posted in the team's channel (#team-<team>), and not in #reviews, is the
// team's rotation PR in any repo the sync sees. It routes only among the team's members (the admin roster, read each
// plan), by fair share within the team: whoever has done least of the team's rotation work in LoadWindow. It never
// routes outside the team: when no member can take it, it is held with a reason on /nag.
type Rotation struct {
	Team string // the admin team (Planner.Teams' name)
	Tag  string // the channel as a DM names it: "#team-platform"
	// Done is, per member, the units of the team's rotation batches they reviewed or were routed (a digest listing,
	// as the cap counts it) in LoadWindow, each batch once. Needing is the units of the team's rotation batches that
	// started needing review in LoadWindow: over the team's size, the team's even share.
	Done    map[string]int
	Needing int
}

// rotationOf is the rotation these PRs route in, or nil: a rotation batch is never mixed with others (its group key
// carries the team), so its first PR says.
func (p *Planner) rotationOf(ms []courtPR) *Rotation {
	if len(ms) == 0 || ms[0].Rotation == "" {
		return nil
	}
	return p.Rotations[ms[0].Rotation]
}

// teamMembers is the roster's members of team, matched without case, sorted.
func (p *Planner) teamMembers(team string) []string {
	var out []string
	for t, ms := range p.Teams {
		if strings.EqualFold(strings.TrimSpace(t), strings.TrimSpace(team)) {
			for _, l := range ms {
				if !slices.Contains(out, l) {
					out = append(out, l)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// Even is the team's even share of its rotation work in LoadWindow.
func (p *Planner) rotationEven(r *Rotation) float64 {
	n := len(p.teamMembers(r.Team))
	if n == 0 {
		return 0
	}
	return float64(r.Needing) / float64(n)
}

// rotationDone is login's rotation work in LoadWindow plus what this plan has handed them in the rotation.
func (p *Planner) rotationDone(r *Rotation, login string) int {
	return r.Done[login] + p.rotHanded[r.Team][login]
}

// rotationOver is the over-target guard within the team: login has done at least OverTargetRatio times the team's
// even share of its rotation work.
func (p *Planner) rotationOver(r *Rotation, login string) bool {
	even := p.rotationEven(r)
	return even > 0 && float64(p.rotationDone(r, login)) >= OverTargetRatio*even
}

// dmable is whether the nag may route a rotation batch to login at all: on NAG_LIVE_ALLOWLIST when it is set, and
// mapped to Slack (reachable). "" when they may, else why not.
func (p *Planner) dmable(login string) string {
	if len(p.Allowlist) > 0 && !p.Allowlist[login] {
		return "not on the allowlist"
	}
	if !p.reachable(login) {
		return "no Slack mapping"
	}
	return ""
}

// rotationPassed is, for each member of the team who can't be a candidate for these PRs at all, why: away, declined,
// not on the allowlist, no Slack mapping. Authors and the admin are left out silently.
func (p *Planner) rotationPassed(ms []courtPR, r *Rotation) []string {
	authors := map[string]bool{}
	notMe := map[string]bool{}
	for _, m := range ms {
		authors[m.Facts.Author] = true
		for k, v := range p.NotMe {
			if l, ok := strings.CutPrefix(k, m.key()+"|"); ok && v {
				notMe[l] = true
			}
		}
	}
	var out []string
	for _, l := range p.teamMembers(r.Team) {
		switch {
		case authors[l] || (p.Admin != "" && l == p.Admin):
		case p.away(l):
			out = append(out, l+" away")
		case notMe[l]:
			out = append(out, l+" declined")
		case p.dmable(l) != "":
			out = append(out, l+" "+p.dmable(l))
		}
	}
	return out
}

// reviewedBatch is whether login reviewed a PR of this batch before: in a rotation they come first, and the guard
// within the team doesn't pass them (it's the batch they started, like one they hold); the cap still applies.
func (p *Planner) reviewedBatch(ms []courtPR, login string) bool {
	return len(p.reviewsBy(p.groupKey(ms), login)) > 0
}

// theirsToday is whether these PRs are already login's: handed to them earlier today or listed to them in this court.
// Their own units count in their rotation work, so the guard within the team must not take them away again.
func (p *Planner) theirsToday(ms []courtPR, login string) bool {
	return p.newToday[login][p.groupKey(ms)] || p.groupFirstListed(ms, login) != ""
}

// rotationChain ranks a rotation batch's candidates: the team's members, never anyone else. Who can be one: not an
// author, the admin, away or struck, "not me" on one of its PRs, unmapped, or off NAG_LIVE_ALLOWLIST when it's set;
// no pool membership and no repo qualification needed. Order, highest first (after any GitHub request, /me ask or
// changes-addressed, which are named before routing, and an acker, whom the walk puts first), the review lane's order
// inside the team:
//  1. a member a digest already listed it to today (a DM sent today isn't contradicted), or who holds it and missed it
//     (the walk skips them, and they hear it moved on);
//  2. an earlier reviewer on the team: the stack rule's (earlierFor: a review on another PR of the batch or the stack,
//     or a same-day listing of another layer), most recent first, then anyone else with a review on the batch;
//  3. whoever holds it from an earlier day, first listed first;
//  4. the rotation: least rotation work done in LoadWindow first, then login.
//
// The walk applies the cap, the guard within the team (not to 1 and 2: theirs today, or a batch they reviewed) and
// the misses; there is no pool to fall back on.
func (p *Planner) rotationChain(ms []courtPR, r *Rotation) chain {
	exclude := p.excluded(ms)
	members := p.teamMembers(r.Team)
	candidate := func(l string) bool { return slices.Contains(members, l) && !exclude(l) && p.dmable(l) == "" }
	picks := p.earlierFor(ms, exclude, candidate)
	earlier, pickAt := map[string]earlierPick{}, map[string]int{}
	for i, pk := range picks {
		earlier[pk.Login], pickAt[pk.Login] = pk, i
	}
	even := p.rotationEven(r)
	type cand struct {
		login, why string
		band       int // 1-4 above
		rank       int // inside band 2: the stack rule's order
		listed     string
		done       int
	}
	var cs []cand
	for _, l := range members {
		if !candidate(l) {
			continue
		}
		c := cand{login: l, done: p.rotationDone(r, l), listed: p.groupFirstListed(ms, l), band: 4, rank: len(picks)}
		c.why = fmt.Sprintf("%s rotation (did %d of the team's units, even %.1f)", r.Tag, c.done, even)
		pk, early := earlier[l]
		switch {
		case c.listed != "" && (c.listed == p.today(l) || p.missedAll(ms, l)):
			c.band = 1
			c.why = "listed it " + c.listed + "; " + c.why
		case early:
			c.band, c.rank = 2, pickAt[l]
			c.why = pk.why + "; " + c.why
		case p.reviewedBatch(ms, l):
			c.band = 2
			c.why = "reviewed this batch before; " + c.why
		case c.listed != "":
			c.band = 3
			c.why = "listed it " + c.listed + "; " + c.why
		}
		cs = append(cs, c)
	}
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.band != b.band {
			return a.band < b.band
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.listed != b.listed {
			return a.listed < b.listed
		}
		if a.done != b.done {
			return a.done < b.done
		}
		return a.login < b.login
	})
	ch := chain{role: "routed", boosts: map[string]string{}, earlier: map[string]earlierPick{}}
	for _, c := range cs {
		ch.people = append(ch.people, c.login)
		ch.reasons = append(ch.reasons, c.why)
		if pk, ok := earlier[c.login]; ok {
			ch.earlier[c.login] = pk // the DM's parenthetical, and no guard: a batch they started
		}
	}
	return ch // no pool: never outside the team
}

// chainFor is a routed batch's chain: its team's rotation, or the router's ranking.
func (p *Planner) chainFor(ms []courtPR) chain {
	if r := p.rotationOf(ms); r != nil {
		return p.rotationChain(ms, r)
	}
	return p.routeChain(ms)
}

// rotationHeld is a held rotation batch's reason: never outside the team, and who on it was passed and why.
func (p *Planner) rotationHeld(ms []courtPR, r *Rotation, reason string) string {
	out := r.Tag + " rotation, never outside " + r.Team + ": " + reason
	if passed := p.rotationPassed(ms, r); len(passed) > 0 {
		out += "; also passed: " + strings.Join(passed, ", ")
	}
	return out
}
