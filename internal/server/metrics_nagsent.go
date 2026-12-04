package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// What the nag really sent ("This needs to make clear what we sent nags about"). Every series here is
// live only: a DM is a recipient's local day with nag_plan rows mode 'live' and sent = 1 (MarkNagSent flags the day's
// would-send rows once Slack took the DM). Shadow never sets sent; redirect does, and is left out by its mode. The
// admin's daily digest has no nag_plan rows and is no DM to a reviewer or author: it isn't counted.

// nagSentWindows are the sent series' windows in days, by the DM's send time.
var nagSentWindows = []int{1, 7, 30}

// nagSentLookback is how far back nag_plan is read: the 30-day window, plus earlier listings that decide whether a
// line was "from previous days" and when a person's next DM came.
const nagSentLookback = 90 * 24 * time.Hour

// Roles of a PR in a sent DM, as its sections say.
const (
	sentAssigned = "assigned" // "Reviews assigned to you today"
	sentPrevious = "previous" // "Reviews assigned to you from previous days"
	sentAsked    = "asked"    // an ask ("(asked by <login>)"), in either list
	sentAuthor   = "author"   // "These PRs have been open for more than N days."
)

var nagSentRoles = []string{sentAssigned, sentPrevious, sentAsked, sentAuthor}

// Outcomes of a reviewer line, before that person's next DM (nag.Routings).
var nagSentOutcomes = []string{"acted", "acked", "declined", "missed", "left", "open"}

var outcomeOf = map[string]string{nag.Acted: "acted", nag.AckedOut: "acked", nag.Declined: "declined", nag.Missed: "missed",
	nag.Resolved: "left", nag.Pending: "open"}

// sentDM is one live DM.
type sentDM struct {
	Login, Day, Kind string
	At               time.Time
	PRs              map[string]map[string]bool // role -> PR keys ("owner/repo#123") listed
}

// nagSentReport is what the live DMs held, and what came of their reviewer lines.
type nagSentReport struct {
	DMs   []sentDM
	Lines []sentLine // one per person, batch and DM day
}

// sentLine is one reviewer line of a live DM and its outcome.
type sentLine struct {
	Login, Group, Day, Outcome string
	At                         time.Time
}

// liveSent reports whether a nag_plan row is part of a DM the nag really sent in live.
// A line past the DM's five ("and N more") is flagged sent under prompt cadence (MarkNagSentRun) but was never in the
// DM's text: it isn't.
func liveSent(r db.NagPlanRow) bool {
	return r.Sent && r.Mode == nag.Live.String() && r.SuppressedBy == ""
}

// nagSent rebuilds the live DMs from nag_plan (plan: its rows since nagSentLookback), what each listed by role, and each reviewer line's outcome.
//
// Roles: an author row is author, an ask row (court asked) asked. A reviewer row is previous when a live DM listed
// that PR to that person on an earlier local day and they haven't reviewed it since (the DM's assignedDay, per PR),
// else assigned. The DM's previous-days list also carries batches the tick had no row for (DMView reads them from
// history): rebuilt as the PRs a live DM listed to that person on an earlier day that were, at the DM's time, still
// open, approved by nobody, and neither reviewed (approval, changes requested, comment review) nor declined by them
// since; a batch already on a line of the DM adds nothing, and the list stops at MaxPRsPerDM lines as the DM's does.
// The author's court after a review by someone else isn't rebuilt (no push history), so this can over-count.
func (s *Server) nagSent(now time.Time, plan []db.NagPlanRow, people map[string]nag.Person) (*nagSentReport, error) {
	group, fate, err := s.nagFates(now, now.Add(-nagSentLookback))
	if err != nil {
		return nil, err
	}
	return buildNagSent(plan, group, fate, now, people), nil
}

func buildNagSent(plan []db.NagPlanRow, group func(string) string, fate map[string]nag.PRFate, now time.Time,
	people map[string]nag.Person) *nagSentReport {
	type listing struct {
		day string
		at  time.Time
	}
	dms := map[string]*sentDM{}
	type rowRef struct {
		dm  string
		row db.NagPlanRow
	}
	var refs []rowRef
	listed := map[string][]listing{} // "owner/repo#123|login" -> live reviewer listings, any order
	for _, r := range plan {
		if !liveSent(r) || (r.Court != "reviewer" && r.Court != "author" && r.Court != "asked") {
			continue // a moved-on line has no line of its own; an escalation goes to nobody's review list
		}
		login := stats.Canonical(r.Recipient)
		at := parseTime(r.At)
		k := login + "|" + r.Day + "|" + r.Kind
		if r.Kind == "queue" {
			k += "|" + r.At // a queue DM per tick, as NagDMsSince counts them
		}
		d := dms[k]
		if d == nil {
			d = &sentDM{Login: login, Day: r.Day, Kind: r.Kind, At: at, PRs: map[string]map[string]bool{}}
			dms[k] = d
		}
		if at.After(d.At) {
			d.At = at // the sending tick: MarkNagSent flags that day's earlier would-send rows too
		}
		refs = append(refs, rowRef{k, r})
		if r.Court == "reviewer" {
			pk := fmt.Sprintf("%s#%d", r.Repo, r.Number)
			listed[pk+"|"+login] = append(listed[pk+"|"+login], listing{r.Day, at})
		}
	}
	// reviewedBy is the time of login's first review on pk in (from, to), or zero.
	reviewedBy := func(pk, login string, from, to time.Time) bool {
		for _, rv := range fate[pk].Reviews {
			if rv.Login == login && nag.Decisive(rv.State) && rv.At.After(from) && rv.At.Before(to) {
				return true
			}
		}
		return false
	}
	// lastBefore is the latest live listing of pk to login on a local day before day.
	lastBefore := func(pk, login, day string) (time.Time, bool) {
		var last time.Time
		for _, l := range listed[pk+"|"+login] {
			if l.day < day && l.at.After(last) {
				last = l.at
			}
		}
		return last, !last.IsZero()
	}
	lineDRs := map[string][]nag.DigestRow{} // dm key -> its reviewer lines' rows, for the outcomes
	add := func(k string, d *sentDM, role, pk string) {
		if d.PRs[role] == nil {
			d.PRs[role] = map[string]bool{}
		}
		d.PRs[role][pk] = true
		if role != sentAuthor {
			lineDRs[k] = append(lineDRs[k], nag.DigestRow{Login: d.Login, PR: pk, Day: d.Day, Role: role, Mode: "live", At: d.At})
		}
	}
	for _, ref := range refs {
		d, r := dms[ref.dm], ref.row
		pk := fmt.Sprintf("%s#%d", r.Repo, r.Number)
		role := sentAssigned
		switch r.Court {
		case "author":
			role = sentAuthor
		case "asked":
			role = sentAsked
		default:
			if last, ok := lastBefore(pk, d.Login, d.Day); ok && !reviewedBy(pk, d.Login, last, d.At) {
				role = sentPrevious
			}
		}
		add(ref.dm, d, role, pk)
	}
	keys := make([]string, 0, len(dms))
	for k := range dms {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// The previous-days batches the tick had no row for.
	for _, k := range keys {
		d := dms[k]
		if d.Kind != "" {
			continue // only the daily DM has the previous-days list
		}
		inDM, prevLines := map[string]bool{}, map[string]bool{}
		for role, prs := range d.PRs {
			for pk := range prs {
				if role != sentAuthor {
					inDM[group(pk)] = true
				}
				if role == sentPrevious {
					prevLines[group(pk)] = true
				}
			}
		}
		type cand struct {
			pk, g string
			first time.Time
		}
		var cands []cand
		for lk, ls := range listed {
			pk, login, _ := strings.Cut(lk, "|")
			if login != d.Login {
				continue
			}
			last, ok := lastBefore(pk, login, d.Day)
			if !ok || inDM[group(pk)] {
				continue
			}
			f, known := fate[pk]
			if !known || (!f.ClosedAt.IsZero() && !f.ClosedAt.After(d.At)) || reviewedBy(pk, login, last, d.At) {
				continue
			}
			if at, ok := f.Declined[login]; ok && at.Before(d.At) {
				continue
			}
			approved := false
			for _, rv := range f.Reviews {
				approved = approved || (rv.State == "APPROVED" && rv.Login != f.Author && rv.At.Before(d.At))
			}
			if approved {
				continue
			}
			first := last
			for _, l := range ls {
				if l.day < d.Day && l.at.Before(first) {
					first = l.at
				}
			}
			cands = append(cands, cand{pk, group(pk), first})
		}
		sort.Slice(cands, func(i, j int) bool {
			if !cands[i].first.Equal(cands[j].first) {
				return cands[i].first.Before(cands[j].first)
			}
			return cands[i].pk < cands[j].pk
		})
		lines := len(prevLines)
		for _, c := range cands {
			if !prevLines[c.g] {
				if lines >= nag.MaxPRsPerDM {
					continue // "and N more on your page": not in the DM
				}
				prevLines[c.g] = true
				lines++
			}
			add(k, d, sentPrevious, c.pk)
		}
	}
	out := &nagSentReport{}
	var drs []nag.DigestRow
	for _, k := range keys {
		out.DMs = append(out.DMs, *dms[k])
		drs = append(drs, lineDRs[k]...)
	}
	loc := func(l string) *time.Location { return nag.Location(people[l].TZ) }
	at := map[string]time.Time{}
	for _, r := range drs {
		lk := r.Login + "|" + group(r.PR) + "|" + r.Day
		if t, ok := at[lk]; !ok || r.At.Before(t) {
			at[lk] = r.At
		}
	}
	for _, rt := range nag.Routings(drs, fate, group, now, loc) {
		out.Lines = append(out.Lines, sentLine{Login: rt.Login, Group: rt.Group, Day: rt.Day, Outcome: outcomeOf[rt.Outcome],
			At: at[rt.Login+"|"+rt.Group+"|"+rt.Day]})
	}
	return out
}

// writeNagSentSeries writes what the nag sent and the SLA split (waiting: stats' SLA waiting set at 4 business hours).
// A failure leaves the other series intact.
func (s *Server) writeNagSentSeries(b *strings.Builder, waiting []stats.Waiting, now time.Time) error {
	people, err := s.nagPeople()
	if err != nil {
		return err
	}
	plan, err := s.store.ListNagPlan(now.Add(-nagSentLookback).UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	sent, err := s.nagSent(now, plan, people)
	if err != nil {
		return err
	}
	writeNagSentMetrics(b, sent, now)
	split, err := s.slaNagSplit(now, waiting, plan)
	if err != nil {
		return err
	}
	writeSLANagMetrics(b, split)
	return nil
}

// writeNagSentMetrics writes reviews_nag_sent_dms, _people, _prs and _outcome_prs.
func writeNagSentMetrics(b *strings.Builder, r *nagSentReport, now time.Time) {
	in := func(at time.Time, days int) bool {
		return now.Sub(at) < time.Duration(days)*24*time.Hour && !at.After(now)
	}
	emitGauge(b, "reviews_nag_sent_dms", "DMs the nag really sent in live (not shadow or redirect; not the admin's digest) in the last N days")
	for _, days := range nagSentWindows {
		n := 0
		for _, d := range r.DMs {
			if in(d.At, days) {
				n++
			}
		}
		fmt.Fprintf(b, "reviews_nag_sent_dms{days=\"%d\"} %d\n", days, n)
	}
	emitGauge(b, "reviews_nag_sent_people", "Distinct people the nag's live DMs went to in the last N days")
	for _, days := range nagSentWindows {
		who := map[string]bool{}
		for _, d := range r.DMs {
			if in(d.At, days) {
				who[d.Login] = true
			}
		}
		fmt.Fprintf(b, "reviews_nag_sent_people{days=\"%d\"} %d\n", days, len(who))
	}
	emitGauge(b, "reviews_nag_sent_prs", "PRs listed in the nag's live DMs in the last N days, each once per role: assigned (today), previous (from previous days), asked, author (open too long)")
	for _, role := range nagSentRoles {
		for _, days := range nagSentWindows {
			prs := map[string]bool{}
			for _, d := range r.DMs {
				if in(d.At, days) {
					for pk := range d.PRs[role] {
						prs[pk] = true
					}
				}
			}
			fmt.Fprintf(b, "reviews_nag_sent_prs{role=%q,days=\"%d\"} %d\n", role, days, len(prs))
		}
	}
	emitGauge(b, "reviews_nag_sent_outcome_prs", "Reviewer lines (assigned, previous, asked) of the nag's live DMs in the last N days, by what happened before that person's next DM")
	for _, o := range nagSentOutcomes {
		for _, days := range nagSentWindows {
			n := 0
			for _, l := range r.Lines {
				if l.Outcome == o && in(l.At, days) {
					n++
				}
			}
			fmt.Fprintf(b, "reviews_nag_sent_outcome_prs{outcome=%q,days=\"%d\"} %d\n", o, days, n)
		}
	}
}

// SLA statuses: what the nag did about each PR breaking the 4-hour first-review SLA.
const (
	slaNagged      = "nagged"
	slaDueToday    = "due-today"
	slaDueNext     = "due-next"
	slaHeld        = "held"
	slaAuthorCourt = "author-court"
	slaOutside     = "outside"
)

// slaKey is a status, or a status and its reason ("held|no-room").
type slaKey struct{ Status, Reason string }

// slaNagSplit classifies each PR of waiting (stats' SLA waiting set) by what the nag did about it, so the counts sum
// to reviews_first_review_sla_waiting_prs exactly. First match wins:
//
//   - nagged: a reviewer line (assigned, previous or asked) of a live DM that went out at or after it was ready.
//   - outside{reason}: not the nag's: not-policy-repo (and not a team rotation's PR); not-open (not in the sync's open PR list); no-facts (open, but
//     its facts are missing, which the planner skips); not-posted (never posted in #reviews) or posted-before-since
//     (first posted before NAG_REVIEWS_SINCE), under the #reviews gate, unless it's a team rotation's PR (first posted
//     in a team channel since NAG_TEAM_CHANNELS_SINCE and never in #reviews: the nag's in any repo); the nag's court is nobody's (draft, wip,
//     blocked, bot-authored, incomplete: the reason is that state).
//   - author-court: the nag's court says it's the author's move (changes requested or a comment review, no push).
//   - held{gate-closed}: the #reviews gate or the sync gate plans nothing now, or the PR was posted in a team channel
//     whose reader is stale; held{mode-<mode>}: the nag isn't live.
//   - due-today: routed to someone whose DM today hasn't gone and whose send slot is still ahead today.
//   - due-next: routed to someone, for their next DM: today's went already or their slot is over (weekends too).
//   - held{reason}: the planner holds it back: its suppress reason (no-candidate, no-room, over-target,
//     everyone-missed, away, ...), over-5 (past the DM's five lines), not-allowlisted (live DMs only the allowlist),
//     not-due (its wait is under the nag's own threshold: 8 working hours, 4 for tier high, half for a re-review, in
//     New York working hours; the SLA counts 4 business hours of the whole UTC weekday), or unplanned (anything else).
func (s *Server) slaNagSplit(now time.Time, waiting []stats.Waiting, plan []db.NagPlanRow) (map[slaKey]int, error) {
	by, err := s.slaNagStatus(now, waiting, plan)
	if err != nil {
		return nil, err
	}
	out := map[slaKey]int{}
	for _, ps := range by {
		out[ps.slaKey]++
	}
	return out, nil
}

// prSLAStatus is one waiting PR (lower-case key) and its status.
type prSLAStatus struct {
	PR string
	slaKey
}

// slaNagStatus is slaNagSplit per PR, one per entry of waiting, in its order.
func (s *Server) slaNagStatus(now time.Time, waiting []stats.Waiting, plan []db.NagPlanRow) ([]prSLAStatus, error) {
	var out []prSLAStatus
	if len(waiting) == 0 {
		return out, nil
	}
	told := map[string][]time.Time{} // PR -> live reviewer-line send times
	for _, r := range plan {
		if liveSent(r) && (r.Court == "reviewer" || r.Court == "asked") {
			pk := strings.ToLower(fmt.Sprintf("%s#%d", r.Repo, r.Number))
			told[pk] = append(told[pk], parseTime(r.At))
		}
	}
	open, err := s.store.ListPRs()
	if err != nil {
		return nil, err
	}
	openPR := map[string]*db.PullRequest{}
	for _, pr := range open {
		openPR[strings.ToLower(fmt.Sprintf("%s#%d", pr.Repo, pr.Number))] = pr
	}
	var posted *nag.Posted
	var gateWhy string
	if s.posted != nil {
		p, err := s.posted.load(now)
		if err != nil {
			gateWhy = err.Error()
		} else {
			posted = &p
		}
	}

	// Team rotations (NAG_TEAM_CHANNELS): a PR first posted in a team
	// channel and not in #reviews is the nag's in any repo, so it is never outside{not-policy-repo} or
	// outside{not-posted}; its status comes from the plan like any other PR's. One posted in a team channel whose
	// reader is stale is held{gate-closed}, as #reviews' PRs are under a closed gate.
	var inReviews map[string]time.Time
	if posted != nil {
		inReviews = posted.At
	}
	rot, err := s.rotationSet(now, open, inReviews)
	if err != nil {
		return nil, err
	}
	rotPR := map[string]bool{}
	for k := range rot.team {
		rotPR[strings.ToLower(k)] = true
	}

	var st *slaPlanState
	plan2 := func() error {
		if st != nil {
			return nil
		}
		var err error
		st, err = s.slaPlanAt(now)
		return err
	}

	for _, w := range waiting {
		pk := strings.ToLower(fmt.Sprintf("%s#%d", w.Repo, w.Number))
		k, err := func() (slaKey, error) {
			for _, at := range told[pk] {
				if !at.Before(w.Ready) {
					return slaKey{slaNagged, ""}, nil
				}
			}
			if rot.stale[pk] != "" && !rotPR[pk] {
				return slaKey{slaHeld, "gate-closed"}, nil
			}
			if !rotPR[pk] && !s.inPolicy(w.Repo) {
				return slaKey{slaOutside, "not-policy-repo"}, nil
			}
			pr := openPR[pk]
			if pr == nil {
				return slaKey{slaOutside, "not-open"}, nil
			}
			if pr.Facts == nil {
				return slaKey{slaOutside, "no-facts"}, nil
			}
			if posted != nil && !rotPR[pk] && !posted.Allows(pk) {
				if _, ok := posted.At[pk]; ok {
					return slaKey{slaOutside, "posted-before-since"}, nil
				}
				return slaKey{slaOutside, "not-posted"}, nil
			}
			if err := plan2(); err != nil {
				return slaKey{}, err
			}
			if gateWhy != "" || st.gateWhy != "" {
				return slaKey{slaHeld, "gate-closed"}, nil
			}
			pp, ok := st.prs[pk]
			if !ok {
				return slaKey{slaOutside, "no-facts"}, nil // facts that don't parse: the planner skips it
			}
			court := nag.NagCourtOf(pp.Title, pp.Draft, pp.Facts)
			switch court.Whose {
			case "nobody":
				return slaKey{slaOutside, court.State}, nil
			case "author":
				return slaKey{slaAuthorCourt, ""}, nil
			}
			if !st.syncGate.Open {
				return slaKey{slaHeld, "gate-closed"}, nil
			}
			if st.mode != nag.Live {
				return slaKey{slaHeld, "mode-" + st.mode.String()}, nil
			}
			best := slaKey{}
			rank := func(k slaKey) int {
				switch k.Status {
				case slaDueToday:
					return 3
				case slaDueNext:
					return 2
				case slaHeld:
					return 1
				}
				return 0
			}
			for _, e := range st.byPR[pk] {
				if e.Court != "reviewer" {
					continue
				}
				var k slaKey
				switch {
				case e.Recipient == "nobody" || (e.Suppressed != "" && e.Suppressed != "window"):
					k = slaKey{slaHeld, e.Suppressed}
				case !s.nagSettings.Allowlist[e.Recipient]:
					k = slaKey{slaHeld, "not-allowlisted"}
				case st.over[e.Recipient+"|"+pk]:
					k = slaKey{slaHeld, "over-5"}
				case st.goneDay[e.Recipient]:
					k = slaKey{slaDueNext, ""}
				default:
					// Its recipient's next send slot from now (Planner.SendAt starts from the top of the day, for /nag).
					local := now.In(nag.Location(st.p.People[e.Recipient].TZ))
					from := local
					if e.Due.After(now) {
						from = e.Due.In(local.Location())
					}
					if nag.NextSlot(from, e.Recipient).Format("2006-01-02") == local.Format("2006-01-02") {
						k = slaKey{slaDueToday, ""}
					} else {
						k = slaKey{slaDueNext, ""}
					}
				}
				if k.Status == slaHeld && k.Reason == "" {
					k.Reason = "unplanned"
				}
				if rank(k) > rank(best) {
					best = k
				}
			}
			if best.Status != "" {
				return best, nil
			}
			if nagWaitBelowThreshold(pp, court, now) {
				return slaKey{slaHeld, "not-due"}, nil
			}
			return slaKey{slaHeld, "unplanned"}, nil
		}()
		if err != nil {
			return nil, err
		}
		out = append(out, prSLAStatus{pk, k})
	}
	return out, nil
}

// slaPlanState is the plan as the live tick would make it, for the SLA split: built at most once a minute (like /nag),
// since planning is most of a scrape's time. Every scrape still classifies the current waiting set, so the split sums
// to the SLA series exactly whatever the cache holds.
type slaPlanState struct {
	at       time.Time
	mode     nag.Mode
	syncGate nag.Gate
	gateWhy  string // the #reviews gate is closed: the planner plans nothing
	p        *nag.Planner
	prs      map[string]nag.PlanPR  // lower-case PR key -> the PR as planned
	byPR     map[string][]nag.Entry // lower-case PR key -> its entries
	over     map[string]bool        // "login|pr" past the five lines of login's DM
	goneDay  map[string]bool        // logins whose DM today already went
}

const slaPlanTTL = time.Minute

func (s *Server) slaPlanAt(now time.Time) (*slaPlanState, error) {
	s.slaPlanMu.Lock()
	defer s.slaPlanMu.Unlock()
	if c := s.slaPlan; c != nil && !now.Before(c.at) && now.Sub(c.at) < slaPlanTTL {
		return c, nil
	}
	st := &slaPlanState{at: now, prs: map[string]nag.PlanPR{}, byPR: map[string][]nag.Entry{}, over: map[string]bool{},
		goneDay: map[string]bool{}}
	st.mode, _ = s.nagMode()
	st.syncGate = s.freshness(now)
	people, err := s.nagPeople()
	if err != nil {
		return nil, err
	}
	p, list, err := s.planner(now, nag.Live, st.syncGate.TierKnown, people)
	var closed *gateClosed
	if errors.As(err, &closed) {
		st.gateWhy = closed.why
	} else if err != nil {
		return nil, err
	}
	st.p = p
	for _, pp := range list {
		st.prs[strings.ToLower(fmt.Sprintf("%s#%d", pp.Repo, pp.Number))] = pp
	}
	if st.gateWhy == "" {
		due := map[string][]nag.Entry{}
		for _, e := range p.Plan(list) {
			pk := strings.ToLower(e.PRKey())
			st.byPR[pk] = append(st.byPR[pk], e)
			if e.Recipient != "nobody" && (e.Suppressed == "" || e.Suppressed == "window") {
				due[e.Recipient] = append(due[e.Recipient], e)
			}
		}
		for login, es := range due {
			_, more, _ := nag.SplitDM(es)
			for _, e := range more {
				st.over[login+"|"+strings.ToLower(e.PRKey())] = true
			}
			day := now.In(nag.Location(people[login].TZ)).Format("2006-01-02")
			gone, err := s.store.NagPlannedDay(day, login, "")
			if err != nil {
				return nil, err
			}
			st.goneDay[login] = gone
		}
	}
	s.slaPlan = st
	return st, nil
}

// nagWaitBelowThreshold is the planner's own "not due yet" for a reviewer-court PR (walk: reviewerThreshold): its wait
// in New York working hours is under 8, 4 for tier high, halved for a re-review state.
func nagWaitBelowThreshold(pp nag.PlanPR, court nag.Court, now time.Time) bool {
	thr := 8.0
	if pp.Tier == "high" {
		thr = 4
	}
	switch court.State {
	case "re-review", "changes-addressed", "comment-addressed", "dismissed", "re-requested":
		thr /= 2
	}
	return nag.WorkingHours(court.Since, now, nag.Location("")) < thr
}

// slaStatuses is the order the split is written in; held and outside reasons follow their status, sorted.
var slaStatuses = []string{slaNagged, slaDueToday, slaDueNext, slaHeld, slaAuthorCourt, slaOutside}

// writeSLANagMetrics writes reviews_sla_waiting_nag_prs. Every status always appears (0 when empty); held and outside
// carry a reason label, one series per reason seen.
func writeSLANagMetrics(b *strings.Builder, split map[slaKey]int) {
	emitGauge(b, "reviews_sla_waiting_nag_prs", "PRs still waiting for a first review past 4 business hours (reviews_first_review_sla_waiting_prs{business_hours=\"4\"}), by what the nag did about each; held and outside carry a reason")
	for _, st := range slaStatuses {
		var reasons []string
		for k := range split {
			if k.Status == st {
				reasons = append(reasons, k.Reason)
			}
		}
		sort.Strings(reasons)
		if st == slaHeld || st == slaOutside {
			if len(reasons) == 0 {
				continue // no reason to name: nothing held or outside
			}
			for _, r := range reasons {
				fmt.Fprintf(b, "reviews_sla_waiting_nag_prs{status=%q,reason=%q} %d\n", st, escapeLabel(r), split[slaKey{st, r}])
			}
			continue
		}
		fmt.Fprintf(b, "reviews_sla_waiting_nag_prs{status=%q} %d\n", st, split[slaKey{st, ""}])
	}
}
