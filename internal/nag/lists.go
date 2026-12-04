package nag

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// the DM's review part is two counted lists, "Reviews assigned to you today" and "Reviews assigned to
// you from previous days", and each person has a page (/me) with the same lists and an "I can't review this" button
// per batch. A batch is a review group (a ticket group, or a PR on its own): what routes, sticks and moves on as one.

// BatchPR is one PR of a batch.
type BatchPR struct{ Key, Name, URL, Title string }

// Batch is one review batch in someone's lists.
type Batch struct {
	Key, Label    string // the group key ("group:ABC-123", or the PR's own key); its ticket, "No ticket" or ""
	PRs           []BatchPR
	Size          string // S, M or L
	Lines, Units  int
	Tier          string    // high or standard: high when any of its PRs is
	Waiting       string    // how long its oldest PR has waited in its court, in the recipient's working hours (/nag)
	Open          string    // how long its oldest PR has been open, as people see it: "1.8 days"
	Opened        time.Time // its oldest PR's Facts.Opened: ready for review, not created
	Updated       bool      // changes they requested, and the author has pushed since (never "re-review")
	UpdatedReview bool      // their comment review, and the author has pushed since
	Asked         []string  // who asked them to review it, when it's an ask: "(asked by <login>)"
	Acked         time.Time // when they said "I'll review this"; zero when they haven't
	Day           string    // the local day it was first assigned to them since their last review on it; "" not yet
	Holder        string    // who has it in the plan now: login itself ("still yours"), someone else, "nobody", or ""
	Status        string    // for the previous-days list: "still yours", "moved on to carol", ...
	Pending       bool      // planned for them but not in a digest yet (the page only)
	Earlier       string    // the stack rule put them first: "you reviewed worker#820 in this stack"
	Since         time.Time
	Tag           string // a team rotation's channel ("#team-platform"), shown after the batch head; "" otherwise
}

// MeLife is how long a /me link works: 30 days from the DM.
const MeLife = 30 * 24 * time.Hour

// meSig is the /me link's signature: its expiry day, then the HMAC over "me", the login and that day.
func (l Links) meSig(login string) string {
	u := l.Now.Add(MeLife).UTC().Format("2006-01-02")
	return u + "." + l.Sign("me", login, u)
}

// MeURL is someone's page, signed when there's a secret: the link every DM ends with.
func (l Links) MeURL(login string) string {
	u := l.BaseURL + "/me?user=" + url.QueryEscape(login)
	if l.Secret != "" {
		u += "&sig=" + url.QueryEscape(l.meSig(login))
	}
	return u
}

// ValidMe checks a /me signature for login at now, in constant time. It returns the expiry day it carries.
func (l Links) ValidMe(login, sig string, now time.Time) (string, bool) {
	until, mac, ok := strings.Cut(sig, ".")
	if !ok || login == "" {
		return "", false
	}
	exp, err := time.Parse("2006-01-02", until)
	if err != nil || now.UTC().After(exp.Add(24*time.Hour)) {
		return "", false
	}
	return until, l.Valid(mac, "me", login, until)
}

// BatchSig signs one action ("decline" or "undo") on one batch for one login, under a /me link's expiry day: the
// page's button carries it, so a page link can't act for anyone else or on any other batch.
func (l Links) BatchSig(action, login, batch, until string) string {
	return l.Sign(action, login, batch, until)
}

// ValidBatch checks BatchSig in constant time.
func (l Links) ValidBatch(sig, action, login, batch, until string) bool {
	return l.Valid(sig, action, login, batch, until)
}

// reviewsBy is login's reviews (approvals, "changes requested" and comment reviews) on the batch or
// routing unit g: on its batch's PRs in the plan, and on those that have since merged or closed (GroupReviews).
func (p *Planner) reviewsBy(g, login string) []time.Time {
	b := baseBatch(g)
	var out []time.Time
	for _, k := range p.batchKeys_[b] {
		out = append(out, p.reviewsOn(k, login)...)
	}
	for _, r := range p.GroupReviews[b] {
		if r.Login == login && Decisive(r.State) {
			out = append(out, r.At)
		}
	}
	return out
}

// reviewsOn is login's reviews on one PR in the plan.
func (p *Planner) reviewsOn(pk, login string) []time.Time {
	var out []time.Time
	for _, r := range p.prs[pk].Facts.Reviews {
		if r.Login == login && Decisive(r.State) {
			out = append(out, r.At)
		}
	}
	return out
}

// history is History, or Listings when it isn't set.
func (p *Planner) history() map[string][]string {
	if p.History != nil {
		return p.History
	}
	return p.Listings
}

// assignedDay is the first local day a digest assigned login any of these PRs (a batch's PRs still theirs) after
// their last review on any of them, or "": the day the batch went into their lists. A review on one of them takes it
// out; a digest after that (a re-review), even later the same day, puts it back. A review on a PR of the batch that
// is no longer theirs (approved, in its author's court, declined) doesn't: the rest stays.
func (p *Planner) assignedDay(keys []string, login string) string {
	var last time.Time
	for _, k := range keys {
		for _, at := range p.reviewsOn(k, login) {
			if at.After(last) {
				last = at
			}
		}
	}
	lastDay := ""
	if !last.IsZero() {
		lastDay = last.In(p.loc(login)).Format("2006-01-02")
	}
	first := ""
	for _, k := range keys {
		days := p.history()[k+"|"+login]
		if p.askedOf(k, login) {
			days = append(slices.Clone(days), p.AskDays[k+"|"+login]...)
		}
		for _, d := range days {
			after := d > lastDay || (d == lastDay && p.HistoryAt[k+"|"+login+"|"+d].After(last))
			if after && (first == "" || d < first) {
				first = d
			}
		}
	}
	return first
}

// declinedBy is true when login said "not me" (or "I can't review this") on any of these PRs.
func (p *Planner) declinedBy(keys []string, login string) bool {
	for _, k := range keys {
		if p.NotMe[k+"|"+login] {
			return true
		}
	}
	return false
}

// BatchOf is the batch a PR in the plan is in, and its PRs' keys.
func (p *Planner) BatchOf(pk string) (string, []string) {
	g, ok := p.batchOf[pk]
	if !ok {
		return "", nil
	}
	return g, p.batchKeys_[g]
}

// UnitOf is the routing unit a PR in the plan is in ("" when it isn't in the plan).
func (p *Planner) UnitOf(pk string) string { return p.groupOf[pk] }

// theirs is whether pk is still in login's court as far as the PR itself goes (a batch lists only the
// PRs still theirs): the reviewer nag still has it (no approval; not with its author after changes requested or a
// comment review without a push since), they haven't declined it, and it isn't named to someone else (back with
// whoever requested changes or commented, or requested of others) unless the plan gives it to them.
func (p *Planner) theirs(pk, login string, gives map[string]bool) bool {
	pr, ok := p.prs[pk]
	if !ok || p.outOfNag(pk) || p.NotMe[pk+"|"+login] {
		return false
	}
	if gives[pk+"|"+login] {
		return true
	}
	// Named to people who can be told (as namedChains has it): theirs only if they're one of them. Named only to
	// people who can't be told, it routes like any other PR.
	named := false
	for _, l := range p.courtOf(pr).People {
		if l == login {
			return true
		}
		named = named || p.tellable(pr, l)
	}
	return !named
}

// gives is "owner/repo#123|login" for every reviewer entry of the plan: who the plan gives each PR to now.
func gives(plan []Entry) map[string]bool {
	out := map[string]bool{}
	for _, e := range plan {
		if e.Court == "reviewer" {
			out[e.PRKey()+"|"+e.Recipient] = true
		}
	}
	return out
}

// batch describes batch g for login with the PRs in keys, in batch order. Its size is the lines of the routing
// units those PRs are in: the whole group's, or a split-off unit's own.
func (p *Planner) batch(g, login string, keys []string) Batch {
	b := Batch{Key: g, Tier: "standard"}
	if len(p.batchKeys_[g]) > 1 && len(keys) > 0 {
		b.Label = p.prs[keys[0]].GroupLabel
	} else if len(keys) == 1 {
		if pr := p.prs[keys[0]]; pr.Group != "" && !strings.HasPrefix(pr.Group, "posted:") {
			b.Label = pr.GroupLabel
		}
	}
	units := map[string]bool{}
	for _, k := range keys {
		pr := p.prs[k]
		if c := p.courtOf(pr); (c.State == "changes-addressed" || c.State == "comment-addressed") && containsStr(c.People, login) {
			if p.requestedChanges(pr, login) {
				b.Updated = true
			} else {
				b.UpdatedReview = true
			}
		}
		if at, ok := p.Acked[k+"|"+login]; ok && (b.Acked.IsZero() || at.Before(b.Acked)) {
			b.Acked = at
		}
		b.PRs = append(b.PRs, BatchPR{Key: k, Name: fmt.Sprintf("%s#%d", shortName(pr.Repo), pr.Number), URL: pr.URL, Title: pr.Title})
		if r := p.Rotations[pr.Rotation]; r != nil && pr.Rotation != "" {
			b.Tag = r.Tag
		}
		if p.tier(pr.Tier) == "high" {
			b.Tier = "high"
		}
		if s := p.courtOf(pr).Since; !s.IsZero() && (b.Since.IsZero() || s.Before(b.Since)) {
			b.Since = s
		}
		if o := pr.Facts.Opened(); !o.IsZero() && (b.Opened.IsZero() || o.Before(b.Opened)) {
			b.Opened = o
		}
		if u := p.groupOf[k]; !units[u] {
			units[u] = true
			b.Lines += p.groupLines[u]
		}
		for _, a := range p.asksFor(k, login) {
			if !containsStr(b.Asked, a.Asker) {
				b.Asked = append(b.Asked, a.Asker)
			}
		}
	}
	sort.Strings(b.Asked)
	b.Units, b.Size = Units(b.Lines), SizeLabel(b.Lines)
	b.Waiting = formatWH(WorkingHours(b.Since, p.Now, p.loc(login)))
	b.Open = OpenFor(b.Opened, p.Now)
	b.Day = p.assignedDay(keys, login)
	return b
}

// inNag is keys without the PRs the reviewer nag no longer has (approved, or changes requested and not pushed since):
// a partly approved batch stays only for its unapproved PRs.
func (p *Planner) inNag(keys []string) []string {
	var out []string
	for _, k := range keys {
		if !p.outOfNag(k) {
			out = append(out, k)
		}
	}
	return out
}

// holders is, per PR, who the plan gives it to now (reviewers only; "nobody" when it waits for one).
func (p *Planner) holders(plan []Entry) map[string][]string {
	out := map[string][]string{}
	for _, e := range plan {
		if e.Court != "reviewer" || e.Role == "asked" {
			continue
		}
		if !containsStr(out[e.PRKey()], e.Recipient) {
			out[e.PRKey()] = append(out[e.PRKey()], e.Recipient)
		}
	}
	return out
}

// holdersOf is who the plan gives any of these PRs to now.
func holdersOf(hold map[string][]string, keys []string) []string {
	var out []string
	for _, k := range keys {
		for _, h := range hold[k] {
			if !containsStr(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

func containsStr(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// status is the previous-days list's word on where a batch's PRs (b.PRs) are now.
func (p *Planner) status(b *Batch, holders []string, login string) {
	var others []string
	nobody := false
	for _, h := range holders {
		switch h {
		case login:
			b.Holder, b.Status = login, "still yours"
			return
		case "nobody":
			nobody = true
		default:
			others = append(others, h)
		}
	}
	switch {
	case len(others) > 0:
		b.Holder, b.Status = others[0], "moved on to "+strings.Join(others, ", ")
	case nobody:
		b.Holder, b.Status = "nobody", "moved on; nobody has it yet"
	default:
		b.Status = "moved on; with its author now"
		for _, pr := range b.PRs {
			if p.courtOf(p.prs[pr.Key]).Whose == "reviewer" {
				b.Status = "moved on; waiting for its next digest"
				break
			}
		}
	}
}

// Lists is login's batches as their page shows them, from this plan (Plan must have run): assigned today (and,
// Pending, planned for them but not in a digest yet), from previous days (every batch a digest assigned them on an
// earlier day that still has a PR in their court, wherever it is now), and passed on (the PRs they declined, still
// open). Each batch lists only its PRs still theirs and is left out when none are.
type Lists struct {
	Today, Previous, Passed []Batch
}

// Units is the batches' total units.
func UnitsOf(bs []Batch) int {
	n := 0
	for _, b := range bs {
		n += b.Units
	}
	return n
}

func (p *Planner) Lists(login string, plan []Entry) Lists {
	hold := p.holders(plan)
	give := gives(plan)
	seen := map[string]bool{}
	told := map[string]map[string]bool{} // batch -> the PRs a digest or this plan gave login
	var cands []string
	add := func(g, pk string) {
		if g == "" {
			return
		}
		if !seen[g] {
			seen[g] = true
			cands = append(cands, g)
		}
		if pk != "" {
			if told[g] == nil {
				told[g] = map[string]bool{}
			}
			told[g][pk] = true
		}
	}
	for k := range p.history() {
		pk, l, ok := strings.Cut(k, "|")
		if ok && l == login {
			if _, open := p.prs[pk]; open {
				add(p.batchOf[pk], pk)
			}
		}
	}
	for _, e := range plan {
		if e.Recipient == login && e.Court == "reviewer" {
			add(p.batchOf[e.PRKey()], e.PRKey())
		}
	}
	for k, v := range p.NotMe {
		if pk, l, ok := strings.Cut(k, "|"); ok && v && l == login {
			if _, open := p.prs[pk]; open {
				add(p.batchOf[pk], "")
			}
		}
	}
	for _, a := range p.LiveAsks() {
		if a.Askee == login {
			add(p.batchOf[a.PR], a.PR)
		}
	}
	sort.Strings(cands)
	today := p.today(login)
	var out Lists
	for _, g := range cands {
		var mine, passed []string
		for _, k := range p.batchKeys_[g] {
			switch {
			case p.NotMe[k+"|"+login]:
				if !p.outOfNag(k) {
					passed = append(passed, k)
				}
			case told[g][k] && (p.theirs(k, login, give) || p.askedOf(k, login)):
				mine = append(mine, k)
			}
		}
		if len(passed) > 0 {
			b := p.batch(g, login, passed)
			p.status(&b, holdersOf(hold, passed), login)
			out.Passed = append(out.Passed, b)
		}
		if len(mine) == 0 {
			continue // nothing of it is theirs any more: out of their lists
		}
		// After a split (an ack or a re-review on some PRs, a miss on the rest), the PRs the plan still gives them and
		// those that moved on are two lines, each with its own status: never "still yours" for PRs someone else has.
		parts := [][]string{mine}
		var held, rest []string
		for _, k := range mine {
			if containsStr(hold[k], login) || p.askedOf(k, login) {
				held = append(held, k)
			} else {
				rest = append(rest, k)
			}
		}
		if len(held) > 0 && len(rest) > 0 {
			parts = [][]string{held, rest}
		}
		for _, keys := range parts {
			out.add(p, g, login, keys, hold, today)
		}
	}
	byAge := func(bs []Batch) {
		sort.SliceStable(bs, func(i, j int) bool {
			if (bs[i].Holder == login) != (bs[j].Holder == login) {
				return bs[i].Holder == login
			}
			if bs[i].Day != bs[j].Day {
				return bs[i].Day < bs[j].Day
			}
			return bs[i].Since.Before(bs[j].Since)
		})
	}
	byAge(out.Today)
	byAge(out.Previous)
	return out
}

// add files the PRs keys of batch g (still login's) under today or previous days.
func (out *Lists) add(p *Planner, g, login string, keys []string, hold map[string][]string, today string) {
	b := p.batch(g, login, keys)
	holders := holdersOf(hold, keys)
	asked := len(b.Asked) > 0 // an ask is theirs whoever the batch routes to
	switch {
	case b.Day == "" && (containsStr(holders, login) || asked):
		b.Pending = true
		if containsStr(holders, login) {
			b.Holder = login
		}
		out.Today = append(out.Today, b)
	case b.Day == today:
		p.status(&b, holders, login)
		b.Status = ""
		out.Today = append(out.Today, b)
	case b.Day != "" && b.Day < today:
		p.status(&b, holders, login)
		if asked && b.Holder != login {
			b.Status = "still yours" // asked of them; Holder stays the routing's, so "I'll review this" isn't offered
		}
		out.Previous = append(out.Previous, b)
	}
}

// DMView is one person's daily DM's review lists: today's batches as the tick shows them, the previous days' (theirs
// still, then moved on), each list's total and units, and what's past its limit.
type DMView struct {
	Today, Previous          []Batch
	TodayN, TodayUnits       int
	PreviousN, PreviousUnits int
	TodayMore, PreviousMore  int
	Authors                  []Entry
	AuthorMore               int
}

// DMView builds login's DM from the entries the tick shows (shown) and those past each list's limit (over), with the
// previous-days list from the plan's history. plan is the whole plan, for where moved-on batches are now. A batch is
// one line, listing only its PRs still theirs, however its PRs route.
func (p *Planner) DMView(login string, plan, shown, over []Entry) DMView {
	var v DMView
	hold := p.holders(plan)
	give := gives(plan)
	lists := p.Lists(login, plan)
	inToday, inPrev := map[string]bool{}, map[string]bool{}
	told := map[string]map[string]bool{} // batch -> the PRs this DM tells login about
	earlier := map[string]string{}       // batch -> the stack rule's note on its line
	var order []Entry
	for _, e := range shown {
		g := p.batchOf[e.PRKey()]
		if e.Earlier != "" && earlier[g] == "" {
			earlier[g] = e.Earlier
		}
		if l := DMList(e); l == "today" || l == "previous" {
			if told[g] == nil {
				told[g] = map[string]bool{}
				order = append(order, e)
			}
			told[g][e.PRKey()] = true
		} else if l == "author" {
			v.Authors = append(v.Authors, e)
		}
	}
	for _, e := range order {
		g := p.batchOf[e.PRKey()]
		var keys []string
		for _, k := range p.batchKeys_[g] {
			if told[g][k] && (p.theirs(k, login, give) || p.askedOf(k, login)) {
				keys = append(keys, k)
			}
		}
		if len(keys) == 0 {
			continue
		}
		b := p.batch(g, login, keys)
		if DMList(e) == "today" && !inToday[g] {
			inToday[g] = true
			b.Earlier = earlier[g]
			v.Today = append(v.Today, b)
		} else if DMList(e) == "previous" && !inPrev[g] {
			inPrev[g] = true
			p.status(&b, holdersOf(hold, keys), login)
			if len(b.Asked) > 0 && b.Holder != login {
				b.Status = "still yours"
			}
			v.Previous = append(v.Previous, b)
		}
	}
	v.TodayN, v.TodayUnits = len(v.Today), UnitsOf(v.Today)
	overToday, authorMore := map[string]bool{}, 0
	for _, e := range over {
		switch DMList(e) {
		case "today":
			if g := p.batchOf[e.PRKey()]; !inToday[g] && !overToday[g] {
				overToday[g] = true
				v.TodayN++
				v.TodayUnits += p.units(p.groupOf[e.PRKey()])
			}
		case "author":
			authorMore++
		}
	}
	v.TodayMore, v.AuthorMore = len(overToday), authorMore
	all := append([]Batch(nil), v.Previous...)
	inDM := map[string]bool{} // the PRs this DM's previous-days lines already carry
	for _, b := range v.Previous {
		for _, pr := range b.PRs {
			inDM[pr.Key] = true
		}
	}
	for _, b := range lists.Previous {
		carried := false
		for _, pr := range b.PRs {
			carried = carried || inDM[pr.Key]
		}
		// A batch this DM already has a line for adds only a part of it that moved on (a split, Lists).
		if !carried && (!inPrev[b.Key] || b.Holder != login) && !inToday[b.Key] && !overToday[b.Key] {
			all = append(all, b)
		}
	}
	v.PreviousN, v.PreviousUnits = len(all), UnitsOf(all)
	if len(all) > MaxPRsPerDM {
		v.Previous, v.PreviousMore = all[:MaxPRsPerDM], len(all)-MaxPRsPerDM
	} else {
		v.Previous = all
	}
	return v
}

// OpenFor is how long something opened at opened has been open at now, as a neutral fact for people (no "waiting", no working hours): "5 hours", "1.8 days", "13 days". "" when opened is unknown.
func OpenFor(opened, now time.Time) string {
	if opened.IsZero() {
		return ""
	}
	d := now.Sub(opened)
	switch {
	case d < time.Hour:
		return "under an hour"
	case d < 2*time.Hour:
		return "1 hour"
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()))
	case d < 10*24*time.Hour:
		return fmt.Sprintf("%.1f days", d.Hours()/24)
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24))
}

// openTag is " (open 1.8 days)", or "" when the age is unknown.
func openTag(open string) string {
	if open == "" {
		return ""
	}
	return " (open " + open + ")"
}

// batchLine is a batch's DM line: "ABC-123 (L): lib#1, api#2 (open 1.8 days) · tier high".
// No units, and the age is a neutral fact in parentheses.
func batchLine(b Batch) string {
	var prs []string
	for _, pr := range b.PRs {
		prs = append(prs, fmt.Sprintf("<%s|%s>", pr.URL, pr.Name))
	}
	var head string
	switch {
	case b.Label != "":
		head = fmt.Sprintf("%s (%s): %s", slackEscape(b.Label), b.Size, strings.Join(prs, ", "))
	case len(b.PRs) == 1:
		head = fmt.Sprintf("%s (%s) %s", prs[0], b.Size, slackEscape(b.PRs[0].Title))
	default:
		head = fmt.Sprintf("(%s): %s", b.Size, strings.Join(prs, ", "))
	}
	if b.Tag != "" {
		head += " (" + slackEscape(b.Tag) + ")" // a team rotation's PR (NAG_TEAM_CHANNELS)
	}
	tag := openTag(b.Open)
	if b.UpdatedReview {
		tag = " (updated after your review)"
	}
	if len(b.Asked) > 0 {
		tag = " (asked by " + strings.Join(b.Asked, ", ") + ")"
	}
	if b.Updated {
		tag = " (updated after your requested changes)"
	}
	if b.Earlier != "" {
		tag += " (" + slackEscape(b.Earlier) + ")" // which earlier PR, nothing else
	}
	parts := []string{head + tag, "tier " + b.Tier}
	if b.Status != "" {
		parts = append(parts, slackEscape(b.Status))
	}
	return "• " + strings.Join(parts, " · ")
}

// RenderDM is one person's daily DM: reviews assigned today, reviews assigned on previous days and
// still open, their own PRs open too long, the mute links, and last the link to their page.
func (l Links) RenderDM(login string, v DMView) string {
	var b strings.Builder
	me := l.MeURL(login)
	list := func(title string, n, _ int, bs []Batch, more int) {
		if n == 0 {
			return
		}
		fmt.Fprintf(&b, "*%s: %d*\n", title, n) // no units in anything people read
		for _, x := range bs {
			b.WriteString(batchLine(x) + "\n")
		}
		if more > 0 {
			fmt.Fprintf(&b, "and %d more on <%s|your page>\n", more, me)
		}
		b.WriteString("\n")
	}
	list("Reviews assigned to you today", v.TodayN, v.TodayUnits, v.Today, v.TodayMore)
	list("Reviews assigned to you from previous days", v.PreviousN, v.PreviousUnits, v.Previous, v.PreviousMore)
	if len(v.Authors) > 0 {
		title := v.Authors[0].Ask
		if title == "" {
			title = OpenTooLongAsk(7)
		}
		fmt.Fprintf(&b, "*%s*\n", title)
		for _, e := range v.Authors {
			says := e.Reason
			if e.Says != "" {
				says = e.Says
			}
			fmt.Fprintf(&b, "• <%s|%s#%d> %s (%s)\n", e.URL, shortName(e.Repo), e.Number, slackEscape(e.Title), slackEscape(says))
		}
		if v.AuthorMore > 0 {
			fmt.Fprintf(&b, "and %d more on <%s|your page>\n", v.AuthorMore, me)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Manage your reviews: <%s>", me)
	return strings.TrimSpace(b.String())
}

// BatchPRs is the keys of batch g's PRs in this plan.
func (p *Planner) BatchPRs(g string) []string { return p.batchKeys_[g] }
