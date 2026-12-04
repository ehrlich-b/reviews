package nag

import (
	"sort"
	"time"
)

// Ask is someone asking a named person to review a PR as well: an explicit request
// for that person, exempt from the cap and the over-target guard, never re-routed for a miss, and listed in their
// next DM under "Reviews assigned to you today" with "(asked by <login>)" in place of the age. It ends when that
// person approves, comments or requests changes on the PR, declines it, the asker cancels it, or the PR merges or
// closes. The asker keeps their own assignment, and nothing is requested on GitHub.
type Ask struct {
	Asker, Askee, PR string
	At               time.Time
}

// askLive is whether a stored ask is still in force in this plan: its PR is open, and the person asked hasn't
// reviewed it or declined it since.
func (p *Planner) askLive(a Ask) bool {
	if _, open := p.prs[a.PR]; !open || p.NotMe[a.PR+"|"+a.Askee] {
		return false
	}
	for _, at := range p.reviewsOn(a.PR, a.Askee) {
		if !at.Before(a.At) {
			return false
		}
	}
	return true
}

// asksFor is the asks in force for login to review pk.
func (p *Planner) asksFor(pk, login string) []Ask {
	var out []Ask
	for _, a := range p.Asks {
		if a.PR == pk && a.Askee == login && p.askLive(a) {
			out = append(out, a)
		}
	}
	return out
}

// askedOf is whether an ask for login to review pk is in force.
func (p *Planner) askedOf(pk, login string) bool { return len(p.asksFor(pk, login)) > 0 }

// LiveAsks is every ask in force in this plan, oldest first (Plan must have run).
func (p *Planner) LiveAsks() []Ask {
	var out []Ask
	for _, a := range p.Asks {
		if p.askLive(a) {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// asked is one entry per PR and person asked, for the asks in force. A person away waits until they're back (the
// entry is kept, suppressed "away"); someone the plan already gives the PR to hears about it once, on that line.
func (p *Planner) asked(plan []Entry) []Entry {
	have := gives(plan)
	done := map[string]bool{}
	var out []Entry
	for _, a := range p.LiveAsks() {
		k := a.PR + "|" + a.Askee
		if done[k] || have[k] {
			continue
		}
		done[k] = true
		pr := p.prs[a.PR]
		var askers []string
		for _, o := range p.asksFor(a.PR, a.Askee) {
			if !containsStr(askers, o.Asker) {
				askers = append(askers, o.Asker)
			}
		}
		cp := courtPR{PlanPR: pr, court: p.courtOf(pr), tier: p.tier(pr.Tier)}
		e := p.base(cp)
		e.Recipient, e.Role = a.Askee, "asked"
		e.Ask = "review: asked by " + joinComma(askers)
		e.Why = "asked by " + joinComma(askers)
		e.Says, e.Reason, e.Due = e.Why, e.Why, a.At
		if e.Since.IsZero() {
			e.Since = a.At
		}
		if d := p.assignedDay([]string{a.PR}, a.Askee); d != "" && d < p.today(a.Askee) {
			e.Held = d
		}
		switch {
		case p.away(a.Askee):
			e.Suppressed = "away"
		case !p.reachable(a.Askee):
			e.Suppressed = "unmapped"
		}
		out = append(out, e)
	}
	return out
}

func joinComma(ls []string) string {
	s := ""
	for i, l := range ls {
		if i > 0 {
			s += ", "
		}
		s += l
	}
	return s
}

// Author is the author of a PR in the plan ("" when unknown or not in the plan).
func (p *Planner) Author(pk string) string { return p.prs[pk].Facts.Author }

// PRName is "api#2328" for a PR in the plan, or the key itself.
func (p *Planner) PRName(pk string) string {
	if pr, ok := p.prs[pk]; ok {
		return shortName(pr.Repo) + "#" + itoa(pr.Number)
	}
	return pk
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
