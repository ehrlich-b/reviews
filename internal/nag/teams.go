package nag

import (
	"slices"
	"sort"
	"strings"
)

// teammatesPassed says why a routed batch whose authors are on a team went to someone who isn't their teammate:
// "teammates passed (web): alice over target, bob at today's cap", or "no teammate in the
// pool (infra)". "" when told is a teammate or no author is on an (on) team.
func (p *Planner) teammatesPassed(ms []courtPR, told string, over, capped, waiting, missed []string) string {
	if p.Router == nil {
		return ""
	}
	var authors []string
	for _, m := range ms {
		if !slices.Contains(authors, m.Facts.Author) {
			authors = append(authors, m.Facts.Author)
		}
	}
	sort.Strings(authors)
	teams := p.Router.AuthorTeams(authors)
	if len(teams) == 0 || p.Router.Teammate(authors, told) != "" || p.sticky(ms, told) {
		return "" // a batch they hold from an earlier day ranks before teammates: nothing was passed
	}
	if _, ok := p.ackedAny(ms, told); ok {
		return ""
	}
	if p.groupFirstListed(ms, told) != "" {
		return "" // already theirs (listed earlier today): the listing that handed it said why
	}
	notMe := map[string]bool{}
	for _, m := range ms {
		for k, v := range p.NotMe {
			if l, ok := strings.CutPrefix(k, m.key()+"|"); ok && v {
				notMe[l] = true
			}
		}
	}
	exclude := p.excluded(ms)
	var passed []string
	seen := map[string]bool{}
	inPool := 0
	for _, t := range teams {
		for _, l := range p.Router.TeamMembers(t) {
			if seen[l] || slices.Contains(authors, l) || (p.Admin != "" && l == p.Admin) {
				continue
			}
			seen[l] = true
			if p.away(l) { // away or struck: a strike also takes them out of the pool
				passed = append(passed, l+" away")
				continue
			}
			if !p.Router.InPool(l) {
				continue
			}
			inPool++
			why := ""
			switch {
			case slices.Contains(missed, l):
				why = "missed it"
			case slices.Contains(over, l):
				why = "over target"
			case slices.Contains(waiting, l):
				why = "held for older work"
			case slices.Contains(capped, l):
				why = "at today's cap"
			case notMe[l]:
				why = "declined"
			case !p.reachable(l):
				why = "no Slack mapping"
			case exclude(l):
				why = "not in the requested team"
			default:
				continue
			}
			passed = append(passed, l+" "+why)
		}
	}
	label := strings.Join(teams, ", ")
	if len(passed) == 0 {
		if inPool == 0 {
			return "no teammate in the pool (" + label + ")"
		}
		return ""
	}
	return "teammates passed (" + label + "): " + strings.Join(passed, ", ")
}
