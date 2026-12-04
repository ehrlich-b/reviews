package nag

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/offday"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// PlanPR is an open PR as the planner sees it.
type PlanPR struct {
	Repo   string
	Number int
	Title  string
	URL    string
	Draft  bool
	Tier   string // low, standard or high; empty when unknown
	Facts  Facts
	// Group is the PR's review group, the same groups the main page shows (its ticket key, from pull_requests.ticket_key),
	// plus PRs with no ticket that were first posted in the same #reviews message as another. Empty: on its own.
	// GroupLabel is how a DM names it: the ticket, or "No ticket" for a message's group.
	Group, GroupLabel string
	// Lines is the PR's changed lines without generated files; FileLines the same per file, when known (for
	// NAG_BOOSTS' share of lines).
	Lines     int
	FileLines map[string]int
	// Rotation is the team whose rotation the PR is in (NAG_TEAM_CHANNELS: first posted in the team's channel and not
	// in #reviews), "" for every other PR. Its Group then carries the team ("XYZ-820@platform"), so a rotation batch
	// never mixes with a #reviews one.
	Rotation string
}

// sizedFiles is the PR's non-generated changed files with their lines; with no line counts, its files at 0 lines.
func (p PlanPR) sizedFiles() []SizedFile {
	var out []SizedFile
	if len(p.FileLines) > 0 {
		for _, f := range sortedLogins(p.FileLines) {
			if !stats.Generated(f) {
				out = append(out, SizedFile{Repo: p.Repo, Path: f, Lines: p.FileLines[f]})
			}
		}
		return out
	}
	for _, f := range p.Facts.Files {
		if !stats.Generated(f) {
			out = append(out, SizedFile{Repo: p.Repo, Path: f})
		}
	}
	return out
}

func (p PlanPR) key() string { return fmt.Sprintf("%s#%d", p.Repo, p.Number) }

// Planner turns open PRs into nag entries: whose court, who is told, and whether it's time.
type Planner struct {
	Now    time.Time
	Router *Router
	People map[string]Person   // for time zones
	Teams  map[string][]string // admin teams: name -> members, for requested teams and teammates first (Router.SetTeams)
	// TeamsOff is NAG_TEAMS_OFF (lower-cased team names): those teams don't count for teammates first.
	TeamsOff map[string]bool
	// Rotations is each team channel's rotation (NAG_TEAM_CHANNELS), by team: PlanPR.Rotation names one.
	Rotations map[string]*Rotation
	// Allowlist is NAG_LIVE_ALLOWLIST: when set, a rotation batch goes only to a member on it.
	Allowlist map[string]bool
	Away      func(string) bool // away or muted: excluded from routing and from DMs
	NotMe     map[string]bool   // "owner/repo#123|login": that person said "not me"
	// Silenced is "owner/repo#123|login": the author silenced that PR's "open too long" line on /me. It stops only
	// that line; the PR still routes, counts and shows everywhere else.
	Silenced map[string]bool
	// Acked is "owner/repo#123|login" -> when that person said "I'll review this" on /me: the batch
	// stays with them, never re-routed for a missed digest, until it's approved, merged or closed, or they decline it.
	Acked map[string]time.Time
	// Listings maps "owner/repo#123|login" to the days the PR was in that person's digest (from nag_plan).
	Listings map[string][]string
	Admin    string // gets the escalation list
	OpenDays int    // the author hears about any PR open this many days; 0 disables
	// Shadow is the /nag page's what-if: everyone counts as reachable and the send window doesn't apply.
	Shadow bool
	// Cadence is NAG_CADENCE. Under Prompt a reviewer hears about a PR as soon as it's theirs, not after the
	// threshold, and the tick (not the planner) applies the send window.
	Cadence Cadence

	// RoleDays maps "owner/repo#123|login|role" to the days a sent (or, outside live, would-send) row listed it: the
	// cap reads role routed/backup, the moved-on line role moved-on.
	RoleDays map[string][]string

	// Set by Plan: reviews (PRs) waiting per person in this plan, and the units of those the router handed out.
	Load, Handed map[string]int
	// NewToday is, per person, the units of the routed PRs or groups newly handed to them on their local day: the cap.
	NewToday map[string]int
	// HeldFor is, per person, the older batch they are held for today (no queue-jumping): it waits
	// because they and everyone else qualified lack room, so they take no newer routed work today. Set by Plan.
	HeldFor map[string]string

	// PRLines is any PR's changed lines without generated files ("owner/repo#123"), for one an earlier tick handed
	// someone today that is no longer in the plan. nil: such a PR counts 1 unit.
	PRLines func(pk string) int

	// History is Listings over all of nag_plan, not just the last 30 days, under the same rule: the "from previous
	// days" list reads it. nil uses Listings.
	History map[string][]string
	// HistoryAt is "owner/repo#123|login|2006-01-02" -> the latest time that day a digest assigned it: a re-review
	// listed after their review the same day still counts as assigned. GroupReviews is a batch's ("group:ABC-123")
	// human reviews on its PRs that are no longer in the plan (merged or closed): a review on any of its PRs counts.
	HistoryAt    map[string]time.Time
	GroupReviews map[string][]Review
	// Asks are the stored asks; the planner keeps those still in force. AskDays is "owner/repo#123|login" ->
	// the days a digest carried an ask for it to them (nag_plan court "asked"), oldest first.
	Asks    []Ask
	AskDays map[string][]string

	// EarlierReviews is, per open PR ("owner/repo#123"), the reviews that count (approval, changes requested, comment
	// review) by humans on other PRs of its batch or stack within HistoryWindow, its author's left out.
	// StackOf maps a PR in a stack (open, merged or closed) to its stack's id, StackKeys a stack's id to its PRs.
	EarlierReviews map[string][]Earlier
	StackOf        map[string]string
	StackKeys      map[string][]string

	stackPicks  map[string][]Earlier // stack id -> who this plan routed which of its PRs to
	listed      map[string][]string  // PR key -> who Listings lists it to (listedBy)
	prs         map[string]PlanPR    // PR key -> the PR, for every PR in the plan
	newToday    map[string]map[string]bool
	handedLines map[string]map[string]int // login -> group -> lines of its PRs earlier ticks handed them today
	planLines   map[string]int            // PR key -> lines, for every PR in the plan
	groupOf     map[string]string         // PR key -> group key, for every PR in the plan
	members     map[string][]string       // group key -> its PRs' short keys, for the page and the DM
	groupKeys   map[string][]string       // group key -> its PRs' keys
	groupLines  map[string]int            // group key -> its PRs' changed lines, generated files left out

	// The display batch: a ticket group (or a #reviews message's group, or a lone PR) as the DM and /me show it, one
	// line however its PRs route. groupOf is the routing unit, which is the batch unless it split (unitOf).
	batchOf      map[string]string   // PR key -> batch key ("group:ABC-123", or the PR's own key)
	batchKeys_   map[string][]string // batch key -> its PRs' keys
	batchMembers map[string][]string // batch key -> its PRs' short names

	courtSince map[string]time.Time           // PR key -> when its reviewer court started, for every reviewer PR in the plan
	rotHanded  map[string]map[string]int      // team -> login -> rotation units this plan handed them
	routedDays map[string]map[string][]string // PR key -> login -> the days a routed or backup row listed it (RoleDays)
}

// units is the size of a group (or lone PR) in this plan in units; one the plan doesn't have counts 1.
func (p *Planner) units(g string) int {
	if l, ok := p.groupLines[g]; ok {
		return Units(l)
	}
	return 1
}

// MissesBeforeReroute is how many digests listing a PR, with no action, before it moves to the next person: after
// one missed digest, the next day's digest goes to the backup.
const MissesBeforeReroute = 1

// misses counts the digests that listed pr to login since their court started and their own last activity on it.
// A digest counts as missed only once its day is over in their zone: today's listing is a chance to act, not a miss,
// so a later tick the same day doesn't hand the PR to the backup hours after the first DM. A digest whose next
// weekday is a company holiday isn't a miss: the batch stays with
// them, and their first digest after the holiday lists it again as theirs; only that digest can be a miss. A weekend
// alone forgives nothing, and a miss that happened before the holiday stays a miss.
func (p *Planner) misses(pr PlanPR, login string, since time.Time) int {
	for _, r := range pr.Facts.Reviews {
		if r.Login == login && Decisive(r.State) { // a comment review is acting too
			since = later(since, r.At)
		}
	}
	day := since.In(p.loc(login)).Format("2006-01-02")
	today := p.Now.In(p.loc(login)).Format("2006-01-02")
	n := 0
	for _, d := range p.Listings[pr.key()+"|"+login] {
		if d > day && d < today && !offday.HolidayNext(d) {
			n++
		}
	}
	return n
}

func digestsLabel(n int) string {
	if n == 1 {
		return "1 digest"
	}
	return fmt.Sprintf("%d digests", n)
}

// firstListed is the first day a digest listed pr to login since its court started, or "".
func (p *Planner) firstListed(pr PlanPR, login string, since time.Time) string {
	day := since.In(p.loc(login)).Format("2006-01-02")
	for _, d := range p.Listings[pr.key()+"|"+login] { // oldest first
		if d > day {
			return d
		}
	}
	return ""
}

// Thresholds in working hours (09:00-17:00 Mon-Fri except company holidays, recipient's time zone). A first review
// waiting a long time is routed like any other: the #reviews start date already bounds the backlog.
const (
	workingDay        = 8.0
	highThreshold     = 4.0
	standardThreshold = workingDay
)

var reReview = map[string]bool{"re-review": true, "changes-addressed": true, "comment-addressed": true, "dismissed": true, "re-requested": true}

func (p *Planner) loc(login string) *time.Location {
	tz := DefaultTZ
	if pp, ok := p.People[login]; ok && pp.TZ != "" {
		tz = pp.TZ
	}
	return loadLocation(tz)
}

func (p *Planner) away(login string) bool { return p.Away != nil && p.Away(login) }

// reachable is true for someone with a Slack mapping: nobody else can be told, so no PR may wait on them.
func (p *Planner) reachable(login string) bool { return p.Shadow || p.People[login].SlackID != "" }

// tier is what thresholds use: High, or Standard for everything else. Low is Standard until the risk-tier file says
// its bot approver is live (design §1); nothing reports that yet.
func (p *Planner) tier(t string) string {
	if t == "high" {
		return "high"
	}
	return "standard"
}

func reviewerThreshold(tier, state string) float64 {
	t := standardThreshold
	if tier == "high" {
		t = highThreshold
	}
	if reReview[state] {
		t /= 2
	}
	return t
}

// tellable is someone the nag could tell about pr: not its author, not away or muted, mapped, and not "not me".
func (p *Planner) tellable(pr PlanPR, login string) bool {
	return login != pr.Facts.Author && !p.away(login) && p.reachable(login) && !p.NotMe[pr.key()+"|"+login]
}

// courtOf is NagCourtOf, except that a request left pending after a (comment-only) review to people none of whom can
// be told routes the PR like any other unapproved one.
func (p *Planner) courtOf(pr PlanPR) Court {
	c := NagCourtOf(pr.Title, pr.Draft, pr.Facts)
	if c.State != "requested" || len(pr.Facts.Reviews) == 0 {
		return c
	}
	for _, l := range c.People {
		if p.tellable(pr, l) {
			return c
		}
	}
	f := pr.Facts
	f.Requested, f.RequestedTeams = nil, nil
	return NagCourtOf(pr.Title, pr.Draft, f)
}

// unitOf is the routing unit of pk (per-PR actions): its batch, or, for a PR someone declined or acked
// without declining or acking the whole batch, the batch plus who did ("group:ABC-123~d:alice"). A mark covers the
// whole batch when it is on every PR of the batch the nag still has (inNag); a whole-batch mark never splits it, so a
// whole-batch decline or ack behaves as before. PRs of one batch with the same partial marks are one unit.
func (p *Planner) unitOf(pk string) string {
	b := p.batchOf[pk]
	keys := p.batchKeys_[b]
	if len(keys) < 2 {
		return b
	}
	live := p.inNag(keys)
	whole := func(m map[string]bool, l string) bool {
		if len(live) == 0 {
			return true
		}
		for _, k := range live {
			if !m[k+"|"+l] {
				return false
			}
		}
		return true
	}
	acked := map[string]bool{}
	for k := range p.Acked {
		acked[k] = true
	}
	var dec, ack []string
	for k, v := range p.NotMe {
		if l, ok := strings.CutPrefix(k, pk+"|"); ok && v && !whole(p.NotMe, l) {
			dec = append(dec, l)
		}
	}
	for k := range p.Acked {
		if l, ok := strings.CutPrefix(k, pk+"|"); ok && !whole(acked, l) && !p.NotMe[pk+"|"+l] {
			ack = append(ack, l)
		}
	}
	if len(dec) == 0 && len(ack) == 0 {
		return b
	}
	sort.Strings(dec)
	sort.Strings(ack)
	u := b
	if len(dec) > 0 {
		u += "~d:" + strings.Join(dec, ",")
	}
	if len(ack) > 0 {
		u += "~a:" + strings.Join(ack, ",")
	}
	return u
}

// baseBatch is the batch a routing unit belongs to.
func baseBatch(u string) string {
	b, _, _ := strings.Cut(u, "~")
	return b
}

// outOfNag is true for a PR the reviewer nag no longer has: approved, or changes requested and the
// author hasn't pushed since. Its author's "open too long" line still applies.
func (p *Planner) outOfNag(pk string) bool {
	pr, ok := p.prs[pk]
	if !ok {
		return true
	}
	return p.courtOf(pr).Whose == "author"
}

// Plan returns every entry that is due, in a stable order. Load (routed reviews waiting per person) is
// assigned oldest-waiting PR first, so the longest-waiting PRs get first pick of reviewers. A routed group is
// planned when its oldest PR comes up, all of it at once.
func (p *Planner) Plan(prs []PlanPR) []Entry {
	if p.Router != nil {
		p.Router.SetTeams(p.Teams, p.TeamsOff) // teammates first: the roster as this plan read it
	}
	p.groupOf, p.members, p.groupLines, p.planLines = map[string]string{}, map[string][]string{}, map[string]int{}, map[string]int{}
	p.prs, p.groupKeys = map[string]PlanPR{}, map[string][]string{}
	p.batchOf, p.batchKeys_, p.batchMembers = map[string]string{}, map[string][]string{}, map[string][]string{}
	for _, pr := range prs {
		p.prs[pr.key()] = pr
		b := pr.key()
		if pr.Group != "" {
			b = "group:" + pr.Group
		}
		p.batchOf[pr.key()] = b
		p.batchKeys_[b] = append(p.batchKeys_[b], pr.key())
		p.batchMembers[b] = append(p.batchMembers[b], fmt.Sprintf("%s#%d", shortName(pr.Repo), pr.Number))
	}
	// A batch routes as one unit unless someone declined or acked only some of its PRs: those PRs
	// split off into their own unit, which routes, sizes and sticks on its own.
	for _, pr := range prs {
		g := p.unitOf(pr.key())
		p.groupOf[pr.key()] = g
		p.members[g] = append(p.members[g], fmt.Sprintf("%s#%d", shortName(pr.Repo), pr.Number))
		p.groupKeys[g] = append(p.groupKeys[g], pr.key())
		p.groupLines[g] += pr.Lines
		p.planLines[pr.key()] = pr.Lines
	}
	var reviewer []courtPR
	for _, pr := range prs {
		if c := p.courtOf(pr); c.Whose == "reviewer" {
			reviewer = append(reviewer, courtPR{PlanPR: pr, court: c, tier: p.tier(pr.Tier)})
		}
	}
	sort.SliceStable(reviewer, func(i, j int) bool { return reviewer[i].court.Since.Before(reviewer[j].court.Since) })
	p.courtSince = map[string]time.Time{}
	for _, cp := range reviewer {
		p.courtSince[cp.key()] = cp.court.Since
	}

	var out []Entry
	p.Load, p.Handed, p.NewToday, p.HeldFor = map[string]int{}, map[string]int{}, map[string]int{}, map[string]string{}
	p.stackPicks, p.listed = map[string][]Earlier{}, nil
	p.rotHanded = map[string]map[string]int{}
	p.seedNewToday()
	var routed []courtPR
	byGroup := map[string][]courtPR{}
	for _, cp := range reviewer {
		if chains, ok := p.namedChains(cp); ok {
			out = append(out, p.named(cp, chains)...) // exempt work first, as before
			continue
		}
		g := p.groupOf[cp.key()]
		if len(byGroup[g]) == 0 {
			routed = append(routed, cp)
		}
		byGroup[g] = append(byGroup[g], cp)
	}
	// Routed batches oldest waiting first (a batch by its oldest PR). One that waits for want of room holds its
	// candidates' leftover room (HeldFor), so no newer batch takes it.
	for _, first := range routed {
		ms := byGroup[p.groupOf[first.key()]]
		out = append(out, p.walk(ms, p.chainFor(ms), true)...)
	}
	for l := range p.newToday {
		p.NewToday[l] = p.usedToday(l)
	}
	out = append(out, p.asked(out)...)
	out = append(out, p.openTooLong(prs)...)
	if !p.Shadow && p.Cadence == Daily {
		p.applyWindows(out)
	}
	return out
}

// OpenTooLongAsk is the "open too long" line, the one thing the nag tells an author: a neutral fact, with no ask to
// close them. It covers every PR open more than the threshold.
func OpenTooLongAsk(days int) string {
	return fmt.Sprintf("These PRs have been open for more than %d days.", days)
}

// openTooLong is the only author nag: every PR open more than OpenDays days, counted from when it was
// marked ready for review (Facts.Opened: the later of created and the last ready event), goes in its
// author's digest whatever its review or approval state. Drafts, bots' PRs and PRs with no known
// author are left out. An away author's entry is kept but suppressed, as routing treats away.
func (p *Planner) openTooLong(prs []PlanPR) []Entry {
	if p.OpenDays <= 0 {
		return nil
	}
	var out []Entry
	limit := time.Duration(p.OpenDays) * 24 * time.Hour
	for _, pr := range prs {
		login, opened := pr.Facts.Author, pr.Facts.Opened()
		if pr.Draft || login == "" || pr.Facts.AuthorKind == "bot" || pr.Facts.AuthorKind == "unknown-author" ||
			opened.IsZero() || p.Now.Sub(opened) <= limit {
			continue
		}
		days := int(p.Now.Sub(opened).Hours() / 24)
		e := Entry{Recipient: login, Repo: pr.Repo, Number: pr.Number, Title: pr.Title, URL: pr.URL, Court: "author",
			Role: "open-too-long", Since: opened, Tier: p.tier(pr.Tier), Ask: OpenTooLongAsk(p.OpenDays),
			Due: opened.Add(limit), Why: fmt.Sprintf("open %d days", days)}
		e.Reason, e.Says = e.Why, e.Why
		if p.away(login) {
			e.Suppressed = "away"
		} else if p.Silenced[pr.key()+"|"+login] {
			e.Suppressed = "silenced"
		}
		out = append(out, e)
	}
	return out
}

// SendAt is when e's recipient would be told about it: their first send slot at or after the later of e's due
// time and the start of today in their zone, and never before it's due, so a line due mid-slot gets its due time.
func (p *Planner) SendAt(e Entry) time.Time {
	loc := p.loc(e.Recipient)
	local := p.Now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	from := later(e.Due.In(loc), today)
	if p.Cadence == Prompt {
		// A reviewer line new in its court goes in a queue DM at the first working moment; the rest in a digest.
		if e.Court == "reviewer" && WorkingHours(e.Since, p.Now, loc) < QueueFreshHours {
			return NextWorkingMoment(later(e.Since.In(loc), today))
		}
		return later(NextDigest(from, e.Recipient), from)
	}
	return later(NextSlot(from, e.Recipient), from)
}

// applyWindows suppresses entries outside the recipient's send slot: a fixed 30 minutes inside 13:00-15:00 local,
// so one tick never carries everyone's digest.
func (p *Planner) applyWindows(es []Entry) {
	for i := range es {
		if es[i].Suppressed == "" && !InSlot(p.Now.In(p.loc(es[i].Recipient)), es[i].Recipient) {
			es[i].Suppressed = "window"
		}
	}
}

func describe(state string) string {
	switch state {
	case "requested":
		return "review requested"
	case "first-review":
		return "needs first review"
	case "re-review":
		return "new commits since review"
	case "re-requested":
		return "re-review requested"
	case "changes-addressed":
		return "updated after your requested changes"
	case "comment-addressed":
		return "updated after your review"
	case "commented":
		return "reviewed, no new commits"
	case "dismissed":
		return "your approval was dismissed by a push"
	case "changes-requested":
		return "changes requested, no new commits"
	case "author-respond":
		return "reviewed, no new commits"
	case "approved":
		return "approved, not merged"
	}
	return state
}

func formatWH(h float64) string {
	if h >= workingDay {
		return fmt.Sprintf("%.1f working days", h/workingDay)
	}
	return fmt.Sprintf("%.1f working hours", h)
}

// AddWorkingHours is the inverse of WorkingHours: the moment h working hours after from, in loc.
func AddWorkingHours(from time.Time, h float64, loc *time.Location) time.Time {
	if from.IsZero() || h <= 0 {
		return from
	}
	left := time.Duration(h * float64(time.Hour))
	t := from.In(loc)
	for day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc); ; day = day.AddDate(0, 0, 1) {
		if offday.Is(day) {
			continue
		}
		start := time.Date(day.Year(), day.Month(), day.Day(), 9, 0, 0, 0, loc)
		end := time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, loc)
		if t.After(start) {
			start = t
		}
		if !end.After(start) {
			continue
		}
		if d := end.Sub(start); d >= left {
			return start.Add(left)
		} else {
			left -= d
		}
	}
}

// WorkingHours counts 09:00-17:00 hours on working days (Monday-Friday, not a company holiday by loc's date) between from and to, in loc.
func WorkingHours(from, to time.Time, loc *time.Location) float64 {
	if from.IsZero() || !to.After(from) {
		return 0
	}
	from, to = from.In(loc), to.In(loc)
	var total time.Duration
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	for !day.After(to) {
		if !offday.Is(day) {
			start := time.Date(day.Year(), day.Month(), day.Day(), 9, 0, 0, 0, loc)
			end := time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, loc)
			if from.After(start) {
				start = from
			}
			if to.Before(end) {
				end = to
			}
			if end.After(start) {
				total += end.Sub(start)
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return total.Hours()
}
