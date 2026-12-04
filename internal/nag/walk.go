package nag

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// courtPR is a PR in a reviewer's court, with its threshold tier.
type courtPR struct {
	PlanPR
	court Court
	tier  string
}

// chain is the ordered people one notification walks: the first who hasn't missed it (and, when routed, isn't at
// the day's cap) is told. Every miss moves it to the next; nobody is ever escalated to the admin.
type chain struct {
	role    string
	people  []string
	reasons []string
	boosts  map[string]string // login -> the boost that applied to them, as /nag shows it
	// pool is the overall pool's ranking for a routed batch, built only when the over-target guard leaves nobody
	// qualified: qualified people under the guard, then the pool under the guard, then nobody.
	pool func() chain
	// earlier is who in people is there as an earlier reviewer of the batch's stack or batch: exempt
	// from the over-target guard, and their DM line says which earlier PR.
	earlier map[string]earlierPick
	// stays is a named chain whose people all missed it and the first reviewed it: told
	// again, the miss test skipped, so nobody hears it moved on.
	stays bool
}

// namedChains is a PR's named people: those asked to review it, or who reviewed it before. ok is false when nobody
// named can be told, and the PR is routed instead.
func (p *Planner) namedChains(cp courtPR) ([]chain, bool) {
	pr, c := cp.PlanPR, cp.court
	var named []string
	for _, l := range c.People {
		if !p.away(l) && p.reachable(l) && l != pr.Facts.Author && !p.NotMe[pr.key()+"|"+l] {
			named = append(named, l)
		}
	}
	switch {
	case len(named) == 0:
		return nil, false
	case c.TellAll:
		var out []chain
		for _, l := range named {
			out = append(out, chain{role: c.State, people: []string{l}, reasons: []string{"asked to review"}})
		}
		return out, true
	}
	// Changes requested and the author pushed since: back to whoever requested them. This is the only
	// named chain besides a request; an earlier review alone never names anyone.
	// A comment review is a review too: after a push it goes back to whoever commented.
	ch := chain{role: c.State, people: named[:min(2, len(named))]}
	for _, l := range ch.people {
		why := "requested changes"
		if !p.requestedChanges(pr, l) {
			why = "reviewed"
		}
		ch.reasons = append(ch.reasons, why)
	}
	return []chain{ch}, true
}

// reviewedPR is whether login has any review on pr (approved, changes requested, a comment review, or dismissed).
func (p *Planner) reviewedPR(pr PlanPR, login string) bool {
	for _, r := range pr.Facts.Reviews {
		if r.Login == login {
			return true
		}
	}
	return false
}

// requestedChanges is whether login's standing review on pr is "changes requested" (else a comment review).
func (p *Planner) requestedChanges(pr PlanPR, login string) bool {
	st := ""
	for _, r := range pr.Facts.Reviews {
		if r.Login == login && (r.State == "APPROVED" || r.State == "CHANGES_REQUESTED") {
			st = r.State
		}
	}
	return st == "CHANGES_REQUESTED"
}

// named tells a PR's named people. A miss moves it from one named person to the next. When every one of them has
// missed it:
//   - if any of them has reviewed this PR (any review state, a comment review included), it stays with the first of
//     those in the chain, told again with no moved-on line and no "re-routed" why: a person who has reviewed a PR
//     never loses it to someone who hasn't because of a miss. So a re-review (comment-
//     or changes-addressed, a re-request) only ever moves between the people who reviewed it;
//   - else (an explicit request to people who never reviewed it) it goes on down the routing ranking like a routed
//     PR (cap included), so a request nobody named will do still reaches someone, and never the admin.
//
// Someone away, unmapped, out of the pool or "not me" on the PR isn't named (namedChains), as before.
func (p *Planner) named(cp courtPR, chains []chain) []Entry {
	ms := []courtPR{cp}
	var people, reasons, roles []string
	allMissed := true
	for _, ch := range chains {
		for i, l := range ch.people {
			people, reasons, roles = append(people, l), append(reasons, ch.reasons[i]), append(roles, ch.role)
			if !p.missedAll(ms, l) {
				allMissed = false
			}
		}
	}
	if allMissed {
		for i, l := range people {
			if p.reviewedPR(cp.PlanPR, l) {
				return p.walk(ms, chain{role: roles[i], people: []string{l}, reasons: []string{reasons[i] + "; missed it, stays with a reviewer"}, stays: true}, false)
			}
		}
	}
	if !allMissed {
		var out []Entry
		for _, ch := range chains {
			if len(ch.people) == 1 && len(chains) > 1 && p.missedAll(ms, ch.people[0]) {
				continue // someone else asked hasn't missed it yet
			}
			out = append(out, p.walk(ms, ch, false)...)
		}
		return out
	}
	rc := p.chainFor(ms)
	all := chain{role: "routed", people: people, reasons: reasons, earlier: rc.earlier}
	for i, l := range rc.people {
		if !slices.Contains(all.people, l) {
			all.people, all.reasons = append(all.people, l), append(all.reasons, rc.reasons[i])
		}
	}
	return p.walk(ms, all, true)
}

// groupKey is the group a routed set of PRs counts as, toward the cap and in the DM.
func (p *Planner) groupKey(ms []courtPR) string { return p.groupOf[ms[0].key()] }

// excluded is who can never take any of these PRs: an author of one of them, the admin, anyone away, unmapped or
// "not me" on one of them, and anyone outside a requested team.
func (p *Planner) excluded(ms []courtPR) func(string) bool {
	authors, notMe := map[string]bool{}, map[string]bool{}
	var team map[string]bool
	for _, m := range ms {
		authors[m.Facts.Author] = true
		for k, v := range p.NotMe {
			if l, ok := strings.CutPrefix(k, m.key()+"|"); ok && v {
				notMe[l] = true
			}
		}
		for _, slug := range m.court.Teams {
			for _, l := range p.Teams[slug] {
				if team == nil {
					team = map[string]bool{}
				}
				team[l] = true
			}
		}
	}
	return func(l string) bool {
		return authors[l] || (p.Admin != "" && l == p.Admin) || p.away(l) || !p.reachable(l) || notMe[l] || (team != nil && !team[l])
	}
}

// routeChain ranks the reviewers for a routed PR or group. One PR keeps the router's ranking. A group goes to the
// first person qualified in the most of its repos, ties by what they owe. People already listed it this court
// come first, in the order they were first listed (sticky), and its whole ranking follows, so each miss moves it
// one person down.
func (p *Planner) routeChain(ms []courtPR) chain {
	exclude := p.excluded(ms)
	var ranked []Scored
	if p.Router != nil {
		ranked = p.Router.RankGroup(routePRs(ms), BoostsFor(p.Router.Boosts, groupFiles(ms)), exclude, p.Handed)
	}
	// Someone in the pool an earlier run listed for one of these PRs stays a candidate even if this router doesn't
	// rank them, so their misses still count.
	have := map[string]bool{}
	for _, s := range ranked {
		have[s.Login] = true
	}
	var listed []string
	for _, m := range ms {
		for k := range p.Listings {
			if l, ok := strings.CutPrefix(k, m.key()+"|"); ok && !have[l] && !exclude(l) && p.Router != nil && p.Router.InPool(l) &&
				p.firstListed(m.PlanPR, l, m.court.Since) != "" {
				have[l] = true
				listed = append(listed, l)
			}
		}
	}
	sort.Strings(listed)
	for _, l := range listed {
		s := Scored{Login: l, Target: p.Router.Target(l), Done: float64(p.Router.Reviewed[l] + p.Handed[l])}
		s.Owes = s.Target - s.Done
		s.Score = s.Owes
		ranked = append(ranked, s)
	}
	first := map[string]string{}
	for _, s := range ranked {
		if d := p.groupFirstListed(ms, s.Login); d != "" {
			first[s.Login] = d
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		di, dj := first[ranked[i].Login], first[ranked[j].Login]
		if (di != "") != (dj != "") {
			return di != ""
		}
		return di < dj
	})
	// Earlier reviewers of the stack or batch next, ahead of an earlier day's holder and the fair-share
	// band (the order is in earliersFirst).
	ranked, earlier := p.earliersFirst(ms, ranked, len(first), first, exclude)
	ch := rankedChain(ranked, exclude)
	for i, l := range ch.people {
		if pk, ok := earlier[l]; ok {
			ch.reasons[i] = pk.why + "; " + ch.reasons[i]
		}
	}
	ch.earlier = earlier
	if p.Router != nil {
		ch.pool = func() chain {
			return rankedChain(p.Router.RankPool(routePRs(ms), BoostsFor(p.Router.Boosts, groupFiles(ms)), exclude, p.Handed), exclude)
		}
	}
	return ch
}

// rankedChain is a routed chain over ranked people, with why each is where they are.
func rankedChain(ranked []Scored, exclude func(string) bool) chain {
	ch := chain{role: "routed", boosts: map[string]string{}}
	for _, s := range ranked {
		if exclude(s.Login) {
			continue
		}
		why := fmt.Sprintf("owes %.1f, path %.2f", s.Owes, s.Path)
		if s.Team != "" {
			why = "teammate (" + s.Team + "), " + why
		}
		if b := s.Boost.String(); b != "" {
			why += ", " + b
			ch.boosts[s.Login] = b
		}
		if s.Fallback {
			why += ", overall pool"
		}
		ch.people = append(ch.people, s.Login)
		ch.reasons = append(ch.reasons, why)
	}
	return ch
}

// routePRs is ms as the router ranks them.
func routePRs(ms []courtPR) []RoutePR {
	out := make([]RoutePR, 0, len(ms))
	for _, m := range ms {
		out = append(out, RoutePR{Repo: m.Repo, Author: m.Facts.Author, Tier: m.tier, Files: m.Facts.Files})
	}
	return out
}

// groupFiles is the non-generated changed files of every PR in ms, with their lines.
func groupFiles(ms []courtPR) []SizedFile {
	var out []SizedFile
	for _, m := range ms {
		out = append(out, m.sizedFiles()...)
	}
	return out
}

// groupFirstListed is the first day a digest listed any of these PRs to login in its current court, or "".
func (p *Planner) groupFirstListed(ms []courtPR, login string) string {
	first := ""
	for _, m := range ms {
		if d := p.firstListed(m.PlanPR, login, m.court.Since); d != "" && (first == "" || d < first) {
			first = d
		}
	}
	return first
}

// missedAll is true when login missed these PRs: a digest's day passed with one of them listed to them and no action,
// they haven't reviewed any PR of the batch (an approval, changes requested or a comment review) since they were
// first listed it, and they haven't acked it. Acting on any PR of a group keeps the group; not having been listed
// the rest doesn't. A named PR whose named people all missed it and one of them reviewed it stays with them anyway
// (named).
func (p *Planner) missedAll(ms []courtPR, login string) bool {
	if _, ok := p.ackedAny(ms, login); ok {
		return false // "I'll review this": it stays with them
	}
	missed := false
	for _, m := range ms {
		if p.misses(m.PlanPR, login, m.court.Since) >= MissesBeforeReroute {
			missed = true
		}
	}
	if !missed {
		return false
	}
	// Any review on any PR of the batch since they were first listed it, a comment review as much as an approval or
	// "changes requested" (Decisive), keeps the rest with them, also on a PR
	// that has left the nag since (with its author now) or merged. A plain conversation comment isn't a review.
	first := p.groupFirstListed(ms, login)
	for _, at := range p.reviewsBy(p.groupKey(ms), login) {
		if first != "" && at.In(p.loc(login)).Format("2006-01-02") >= first {
			return false
		}
	}
	return true
}

func (p *Planner) today(login string) string { return p.Now.In(p.loc(login)).Format("2006-01-02") }

// seedNewToday counts what earlier ticks today already handed each person: a batch routed to them today that they
// didn't hold going into today (holds), the same test the walk's cap applies, so /nag's "new today" column and the
// cap count the same thing.
func (p *Planner) seedNewToday() {
	p.newToday, p.handedLines = map[string]map[string]bool{}, map[string]map[string]int{}
	p.routedDays = map[string]map[string][]string{}
	type handed struct{ pk, login string }
	var todays []handed
	for k, days := range p.RoleDays {
		i := strings.LastIndexByte(k, '|')
		if i < 0 || len(days) == 0 {
			continue
		}
		role := k[i+1:]
		if role != "routed" && role != "backup" {
			continue
		}
		pk, login, ok := strings.Cut(k[:i], "|")
		if !ok {
			continue
		}
		if p.routedDays[pk] == nil {
			p.routedDays[pk] = map[string][]string{}
		}
		p.routedDays[pk][login] = append(p.routedDays[pk][login], days...)
		if slices.Contains(days, p.today(login)) {
			todays = append(todays, handed{pk, login})
		}
	}
	for _, h := range todays {
		pk, login := h.pk, h.login
		g := p.groupOf[pk]
		if g == "" {
			g = pk
		}
		if p.holds(p.batchKeys(g), login) {
			continue
		}
		p.take(login, g)
		if p.handedLines[login] == nil {
			p.handedLines[login] = map[string]int{}
		}
		p.handedLines[login][g] += p.prLines(pk)
	}
}

// prLines is a PR's changed lines without generated files: from the plan, else from PRLines (a PR handed earlier
// today that has since merged or left the plan still has its size), else 0.
func (p *Planner) prLines(pk string) int {
	if n, ok := p.planLines[pk]; ok {
		return n
	}
	if p.PRLines != nil {
		return p.PRLines(pk)
	}
	return 0
}

func (p *Planner) take(login, group string) {
	if p.newToday[login] == nil {
		p.newToday[login] = map[string]bool{}
	}
	p.newToday[login][group] = true
}

// usedToday is the units newly handed to login today. A group handed by an earlier tick counts at the larger of its
// size now and the size of the PRs that tick handed, so one that merged or shrank since doesn't free cap.
func (p *Planner) usedToday(login string) int {
	n := 0
	for g := range p.newToday[login] {
		n += max(p.units(g), Units(p.handedLines[login][g]))
	}
	return n
}

// sticky is true when login has held these PRs since an earlier day: it doesn't count against today's cap, the
// over-target guard doesn't apply, and it is never moved for either.
func (p *Planner) sticky(ms []courtPR, login string) bool {
	return p.holds(p.batchKeys(p.groupKey(ms)), login)
}

// batchKeys is the PR keys of batch g in this plan, or g itself for a lone PR the plan doesn't have.
func (p *Planner) batchKeys(g string) []string {
	if ks := p.groupKeys[g]; len(ks) > 0 {
		return ks
	}
	return []string{g}
}

// holds is true when login holds the batch (its PRs' keys) going into today: a digest listed them one of its PRs on
// an earlier day, in that PR's current court, and no digest has routed any of its PRs to anyone else since. Having
// once been listed one PR of a batch that has since gone to someone else isn't holding it: if alice was listed
// api#2326 on two days, then ABC-6202 went to bob and came back to alice, it is new work for her,
// which the cap must count.
func (p *Planner) holds(keys []string, login string) bool {
	today := p.today(login)
	last := ""
	for _, k := range keys {
		from := ""
		if since, ok := p.courtSince[k]; ok {
			from = since.In(p.loc(login)).Format("2006-01-02")
		}
		days := append(slices.Clone(p.Listings[k+"|"+login]), p.routedDays[k][login]...)
		for _, d := range days {
			if d > from && d < today && d > last {
				last = d
			}
		}
	}
	if last == "" {
		return false
	}
	for _, k := range keys {
		for other, days := range p.routedDays[k] {
			if other == login {
				continue
			}
			for _, d := range days {
				if d > last {
					return false
				}
			}
		}
	}
	return true
}

// overTarget is the over-target guard (OverTargetRatio): login has done at least OverTargetRatio times their target
// in LoadWindow and may not be newly handed these PRs, unless they acked them or hold them from an earlier day.
func (p *Planner) overTarget(ms []courtPR, login string) bool {
	if r := p.rotationOf(ms); r != nil {
		if !p.rotationOver(r, login) || p.reviewedBatch(ms, login) || p.theirsToday(ms, login) { // the guard within the team
			return false
		}
	} else if p.Router == nil || !p.Router.OverTarget(login) {
		return false
	}
	if _, ok := p.ackedAny(ms, login); ok {
		return false
	}
	return !p.sticky(ms, login)
}

// underCap is whether login may be newly handed group today: RoutedCap units newly routed a local day, so a
// group that would take them past it goes to the next person instead.
func (p *Planner) underCap(ms []courtPR, login string) bool {
	g := p.groupKey(ms)
	if _, ok := p.ackedAny(ms, login); ok {
		return true // they said they'll review it
	}
	return p.sticky(ms, login) || p.newToday[login][g] || p.usedToday(login)+p.units(g) <= RoutedCap
}

// heldForOlder is the no-queue-jumping rule: an older batch login lacked room for is waiting today, so
// they aren't newly handed this newer one, even if it would fit. A batch they acked, hold from an earlier day, or
// were already handed today isn't new work, and is exempt like it is from the cap.
func (p *Planner) heldForOlder(ms []courtPR, login string) bool {
	if p.HeldFor[login] == "" {
		return false
	}
	if _, ok := p.ackedAny(ms, login); ok {
		return false
	}
	return !p.sticky(ms, login) && !p.newToday[login][p.groupKey(ms)]
}

// batchName is how /nag and a "held for older work" note name a batch: its ticket, a no-ticket group's PRs, or the
// lone PR.
func (p *Planner) batchName(ms []courtPR) string {
	g := p.groupKey(ms)
	m := ms[0]
	if len(p.members[g]) <= 1 || m.GroupLabel == "" {
		return fmt.Sprintf("%s#%d", shortName(m.Repo), m.Number)
	}
	if m.Group == "" || strings.HasPrefix(m.Group, "posted:") {
		return m.GroupLabel + ": " + strings.Join(p.members[g], ", ")
	}
	return m.GroupLabel
}

// HeldBackReason is why nobody can take a batch, the dominant cause first and then the others:
// "nobody has room today (at today's cap: 12; over target: alice, bob)". "everyone qualified is over target" and
// "everyone missed it" are said only when that is the whole reason. capped is who was at today's cap, waiting who is
// held for older work, over who is over target, missed who missed it. It returns the suppression code, the reason
// (a long list as a count) and the same reason with every name, for nag_plan.
func HeldBackReason(capped, waiting, over, missed []string) (code, why, full string) {
	type cause struct {
		label string
		who   []string
		sep   string
	}
	room := len(capped) + len(waiting)
	all := []cause{{"at today's cap", capped, " "}, {"held for older work", waiting, " "}, {"over target", over, ", "}, {"missed", missed, ", "}}
	list := func(c cause, names bool) string {
		if !names && len(c.who) > 3 {
			return fmt.Sprintf("%s: %d", c.label, len(c.who))
		}
		return c.label + ": " + strings.Join(c.who, c.sep)
	}
	parts := func(cs []cause, names bool) string {
		var s []string
		for _, c := range cs {
			if len(c.who) > 0 {
				s = append(s, list(c, names))
			}
		}
		return strings.Join(s, "; ")
	}
	var head string
	var first, rest []cause
	switch {
	case room == 0 && len(over) == 0 && len(missed) == 0:
		return "no-candidate", "no routable reviewer", "no routable reviewer"
	case room == 0 && len(missed) == 0:
		w := "everyone qualified is over target: " + strings.Join(over, ", ")
		return "over-target", w, w
	case room == 0 && len(over) == 0:
		w := "everyone missed it: " + strings.Join(missed, ", ")
		return "everyone-missed", w, w
	case room >= len(over) && room >= len(missed):
		code, head = "no-room", "nobody has room today"
		first, rest = all[:2], []cause{all[2], all[3]}
		if len(missed) > len(over) {
			rest = []cause{all[3], all[2]}
		}
	case len(over) >= len(missed):
		code, head = "over-target", "most qualified are over target"
		first, rest = all[2:3], []cause{all[0], all[1], all[3]}
	default:
		code, head = "everyone-missed", "most qualified missed it"
		first, rest = all[3:], all[:3]
	}
	cs := append(slices.Clone(first), rest...)
	return code, head + " (" + parts(cs, false) + ")", head + " (" + parts(cs, true) + ")"
}

// HeldBackHeadline is a held-back reason's headline, as /nag's status shows it: "nobody has room today".
func HeldBackHeadline(why string) string {
	if i := strings.IndexAny(why, "(:"); i > 0 {
		return strings.TrimSpace(why[:i])
	}
	return why
}

// walk tells the first person in ch who hasn't missed these PRs (and, routed, has room under the cap) about each of
// them. Whoever missed them hears once that they moved on. When nobody is left, nobody is told: the page lists the
// PRs as everyone missed.
func (p *Planner) walk(ms []courtPR, ch chain, routed bool) []Entry {
	g := p.groupKey(ms)
	ch = p.ackersFirst(ms, ch)
	told, idx, why, boost := "", -1, "", ""
	var missed, capped, over, waiting []string
	seen := map[string]bool{}
	try := func(c chain) {
		for i, l := range c.people {
			if seen[l] {
				continue
			}
			seen[l] = true
			if !c.stays && p.missedAll(ms, l) {
				missed = append(missed, l)
				continue
			}
			if _, early := c.earlier[l]; routed && !early && p.overTarget(ms, l) {
				over = append(over, l)
				continue
			}
			if routed && p.heldForOlder(ms, l) {
				waiting = append(waiting, l)
				continue
			}
			if routed && !p.underCap(ms, l) {
				capped = append(capped, l)
				continue
			}
			told, idx, why, boost = l, i, c.reasons[i], c.boosts[l]
			return
		}
	}
	try(ch)
	fromPool := false
	if told == "" && routed && len(over) > 0 && ch.pool != nil {
		// Everyone qualified left is over target: the overall pool, under the same guard, before nobody.
		try(ch.pool())
		fromPool = told != ""
	}
	var out []Entry
	if told == "" {
		if routed {
			// No queue-jumping: whoever lacked room for this batch takes no newer routed work today, so
			// what waits is the newest. Those who weren't candidates, or were left out for another reason, are free.
			for _, l := range capped {
				if p.HeldFor[l] == "" && p.usedToday(l) < RoutedCap { // someone full has no room to hold
					p.HeldFor[l] = p.batchName(ms)
				}
			}
		}
		code, reason, full := HeldBackReason(capped, waiting, over, missed)
		if r := p.rotationOf(ms); r != nil {
			reason, full = p.rotationHeld(ms, r, reason), p.rotationHeld(ms, r, full)
		}
		for _, m := range ms {
			thr := reviewerThreshold(m.tier, m.court.State)
			wh := WorkingHours(m.court.Since, p.Now, p.loc(""))
			if wh < thr && len(missed) == 0 {
				continue
			}
			e := p.base(m)
			e.Recipient, e.Role = "nobody", ch.role
			e.Ask, e.Due = describe(m.court.State), AddWorkingHours(m.court.Since, thr, p.loc(""))
			e.Suppressed, e.Why = code, reason
			e.Reason = describe(m.court.State) + ": " + full
			out = append(out, e)
		}
		return out
	}
	note := ""
	if routed {
		if !p.sticky(ms, told) {
			p.take(told, g)
			if pk, ok := ch.earlier[told]; ok && !fromPool {
				note = pk.note // the rule put them first: their DM line says which earlier PR
			}
		}
		p.notePicked(ms, told)
	}
	if at, ok := p.ackedAny(ms, told); ok {
		why = "acked " + at.In(p.loc(told)).Format("Mon Jan 2") + "; " + why
	} else if len(missed) > 0 {
		why = fmt.Sprintf("re-routed from %s after %s with no action; %s", strings.Join(missed, ", "), digestsLabel(MissesBeforeReroute), why)
	} else if !fromPool && idx+1 < len(ch.people) {
		why += ", next " + ch.people[idx+1]
	}
	if len(over) > 0 {
		why += ", skipped, over target: " + strings.Join(over, " ")
	}
	if len(waiting) > 0 {
		var held []string
		for _, l := range waiting {
			held = append(held, l+" ("+p.HeldFor[l]+")")
		}
		why += ", skipped, held for older work: " + strings.Join(held, ", ")
	}
	if len(capped) > 0 {
		why += ", skipped at today's cap: " + strings.Join(capped, " ")
	}
	if routed {
		if r := p.rotationOf(ms); r != nil {
			if p.rotHanded[r.Team] == nil {
				p.rotHanded[r.Team] = map[string]int{}
			}
			if !p.sticky(ms, told) && p.groupFirstListed(ms, told) == "" {
				p.rotHanded[r.Team][told] += p.units(g) // already theirs: Done counts it
			}
		} else if _, early := ch.earlier[told]; !(early && !fromPool) {
			// Not when the earlier-reviewer rule placed them: they came before every teammate, and its why says so.
			if note := p.teammatesPassed(ms, told, over, capped, waiting, missed); note != "" {
				why += ", " + note
			}
		}
	}
	if routed {
		p.Handed[told] += p.units(g)
	}
	for _, m := range ms {
		p.Load[told]++
		thr := reviewerThreshold(m.tier, m.court.State)
		wh := WorkingHours(m.court.Since, p.Now, p.loc(told))
		if wh < thr && !p.Shadow && p.Cadence == Daily {
			continue
		}
		e := p.base(m)
		e.Recipient, e.Role, e.Boost, e.Earlier = told, ch.role, boost, note
		// The whole batch's history, not just these PRs': a requested or re-review PR walks alone, and its group must
		// land in one DM list.
		if d := p.assignedDay(p.heldKeys(ms, told), told); d != "" && d < p.today(told) {
			e.Held = d
		}
		if routed && len(missed) > 0 {
			e.Role = "backup"
		}
		e.Ask, e.Due = "review: "+describe(m.court.State), AddWorkingHours(m.court.Since, thr, p.loc(told))
		e.Reason = fmt.Sprintf("%s (%s), %s waiting, tier %s", describe(m.court.State), why, formatWH(wh), m.tier)
		e.Says = fmt.Sprintf("%s%s, tier %s", describe(m.court.State), openTag(OpenFor(m.Facts.Opened(), p.Now)), m.tier) // a neutral fact, not "waiting"
		e.Why = why
		if p.Cadence == Prompt {
			e.Due = m.court.Since
		} else if wh < thr {
			e.Suppressed = "not-due" // shadow only: in their load, not told yet
		}
		out = append(out, e)
	}
	for _, l := range missed {
		if e, ok := p.movedOn(ms, l, told); ok {
			out = append(out, e)
		}
	}
	return out
}

// heldKeys is the PRs of ms's batch still login's, for the day it went into their lists: the whole batch's history,
// not just these PRs' (a requested or re-review PR walks alone, and its batch must land in one DM list), but only the
// PRs still theirs, and always the PRs they're told about now.
func (p *Planner) heldKeys(ms []courtPR, login string) []string {
	now := map[string]bool{}
	for _, m := range ms {
		now[m.key()+"|"+login] = true
	}
	var keys []string
	for _, k := range p.batchKeys_[p.batchOf[ms[0].key()]] {
		if p.theirs(k, login, now) {
			keys = append(keys, k)
		}
	}
	return keys
}

// ackedAny is when login acked any of these PRs ("I'll review this"), the earliest, and whether they did.
func (p *Planner) ackedAny(ms []courtPR, login string) (time.Time, bool) {
	var first time.Time
	for _, m := range ms {
		if at, ok := p.Acked[m.key()+"|"+login]; ok && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	return first, !first.IsZero()
}

// ackersFirst puts whoever acked these PRs at the head of ch, adding them if the ranking left them out, as long as
// they can still be told about every one of them: an acked batch stays with that person.
func (p *Planner) ackersFirst(ms []courtPR, ch chain) chain {
	var ackers []string
	for k := range p.Acked {
		for _, m := range ms {
			if l, ok := strings.CutPrefix(k, m.key()+"|"); ok && !slices.Contains(ackers, l) {
				ackers = append(ackers, l)
			}
		}
	}
	if len(ackers) == 0 {
		return ch
	}
	sort.Strings(ackers)
	out := chain{role: ch.role, boosts: ch.boosts, earlier: ch.earlier, stays: ch.stays}
	rot := p.rotationOf(ms)
	for _, l := range ackers {
		if rot != nil && (!slices.Contains(p.teamMembers(rot.Team), l) || p.dmable(l) != "") {
			continue // a team rotation's batch never goes outside the team, an ack included
		}
		ok := true
		for _, m := range ms {
			ok = ok && p.tellable(m.PlanPR, l)
		}
		if !ok {
			continue
		}
		why := "acked"
		if i := slices.Index(ch.people, l); i >= 0 {
			why = ch.reasons[i]
		}
		out.people, out.reasons = append(out.people, l), append(out.reasons, why)
	}
	for i, l := range ch.people {
		if !slices.Contains(out.people, l) {
			out.people, out.reasons = append(out.people, l), append(out.reasons, ch.reasons[i])
		}
	}
	return out
}

// MovedOnAsk is the line someone who missed a review hears once it has moved to the next reviewer.
func MovedOnAsk(what, next string) string {
	return fmt.Sprintf("I assigned this review to you and it moved on: %s (now with %s)", what, next)
}

// movedOn is the one line login hears about these PRs moving on to next, unless a digest already carried it.
func (p *Planner) movedOn(ms []courtPR, login, next string) (Entry, bool) {
	for _, m := range ms {
		if len(p.RoleDays[m.key()+"|"+login+"|moved-on"]) > 0 {
			return Entry{}, false
		}
	}
	m := ms[0]
	what := fmt.Sprintf("%s#%d", shortName(m.Repo), m.Number)
	if m.GroupLabel != "" && len(ms) > 1 {
		what = m.GroupLabel
		if m.Group == "" || strings.HasPrefix(m.Group, "posted:") {
			// A #reviews message's group has no ticket to name: name its PRs.
			var prs []string
			for _, o := range ms {
				prs = append(prs, fmt.Sprintf("%s#%d", shortName(o.Repo), o.Number))
			}
			what = strings.Join(prs, ", ")
		}
	}
	e := p.base(m)
	e.Recipient, e.Court, e.Role = login, "moved", "moved-on"
	e.Ask = MovedOnAsk(what, next)
	e.Says, e.Why, e.Reason, e.Due = e.Ask, e.Ask, e.Ask, p.Now
	if len(ms) > 1 {
		e.Group = p.groupKey(ms)
	}
	if p.away(login) || !p.reachable(login) {
		e.Suppressed = "away"
	}
	return e, true
}

// base is the entry fields every line about m shares.
func (p *Planner) base(m courtPR) Entry {
	e := Entry{Repo: m.Repo, Number: m.Number, Title: m.Title, URL: m.URL, Court: "reviewer", Since: m.court.Since, Tier: m.tier}
	g := p.groupOf[m.key()]
	if len(p.members[g]) > 1 {
		e.Group, e.GroupPRs = g, p.members[g]
	}
	if b := p.batchOf[m.key()]; len(p.batchKeys_[b]) > 1 {
		e.Batch, e.GroupLabel = b, m.GroupLabel // one DM line per batch, however its PRs route
	}
	e.Lines = p.groupLines[g]
	e.Units, e.Size = Units(e.Lines), SizeLabel(e.Lines)
	if r := p.Rotations[m.Rotation]; r != nil && m.Rotation != "" {
		e.Rotation = r.Tag
	}
	return e
}
