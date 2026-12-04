package server

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/offday"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// nagPageTTL is how long a computed /nag page is served before it's planned again.
const nagPageTTL = 60 * time.Second

type nagLine struct {
	PR, URL, Tier, Ask, Waiting, Why string
	Group                            string // "ABC-123: lib#2036 api#2588" when it routes with others
	When, Limit                      string // "would have nagged Thu 2:30 PM ET"; `in "and N more"` past the DM's limit
	NotDue                           bool   // handed to them but under the threshold: in their load, not told yet
	at                               time.Time
}

// nagDM is one person's DM as they'd read it, with no signed links.
type nagDM struct {
	When, Login, Text string
	PRs, Lines, More  int // PRs and lines shown; More is the lines behind "and N more"
	NoSlack           bool
	at                time.Time
}

// nagDMs is everyone's next DM, as the tick builds it: the DM's limit counts lines (a group is one), and the lines
// past MaxPRsPerDM go into "and N more". inMore says, per "login|owner/repo#123", which PRs those are.
func (s *Server) nagDMs(p *nag.Planner, entries []nag.Entry, sendAt func(nag.Entry) time.Time, people map[string]nag.Person, now time.Time) ([]nagDM, map[string]string) {
	due := map[string][]nag.Entry{}
	for _, e := range entries {
		if e.Suppressed == "" && e.Recipient != "nobody" {
			due[e.Recipient] = append(due[e.Recipient], e)
		}
	}
	links := nag.Links{BaseURL: s.publicURL, Now: now} // no secret: no signed links on a public page
	inMore := map[string]string{}
	var out []nagDM
	for _, r := range sortedKeys(due) {
		shown, more, moreLines := nag.SplitDM(firstDM(due[r], sendAt, nag.Location(people[r].TZ)))
		for _, e := range more {
			inMore[r+"|"+e.PRKey()] = fmt.Sprintf("in \"and %d more\"", moreLines)
		}
		dm := nagDM{Login: r, PRs: len(shown), Lines: nag.DMLines(shown), More: moreLines, NoSlack: people[r].SlackID == "",
			Text: slackPlain(links.RenderDM(r, p.DMView(r, entries, shown, more)))}
		for _, e := range shown {
			if at := sendAt(e); dm.at.IsZero() || at.Before(dm.at) {
				dm.at = at
			}
		}
		dm.When = whenLabel(dm.at, now)
		out = append(out, dm)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].at.Equal(out[j].at) {
			return out[i].at.Before(out[j].at)
		}
		return out[i].Login < out[j].Login
	})
	return out, inMore
}

// nagClean is "Thursday's first digest (clean start)": the plan as the first live tick makes it. Live counts misses,
// moved-on lines and today's cap only from rows a DM really carried (sent = 1), and shadow sent none, so nobody has
// missed anything yet and nothing has moved on.
type nagClean struct {
	DMs    []nagDM
	People []nagCleanRow
	Why    string // why it can't be shown, when it can't
}

type nagCleanRow struct {
	Login                                      string
	Lines, Groups, Units, NewToday, Cap, ReRev int
	Owes, Target, Done                         float64
}

// cleanStart plans as the first live tick would: the planner reads nag_plan under live's rule (sent rows only), with
// the page's shadow assumptions otherwise (everyone reachable, every slot today).
func (s *Server) cleanStart(now time.Time, tierKnown bool, people map[string]nag.Person) (nagClean, error) {
	p, prs, err := s.planner(now, nag.Live, tierKnown, people)
	var closed *gateClosed
	if errors.As(err, &closed) {
		return nagClean{Why: closed.why}, nil
	} else if err != nil {
		return nagClean{}, err
	}
	p.Shadow = true
	entries := p.Plan(prs)
	c := nagClean{}
	c.DMs, _ = s.nagDMs(p, entries, func(e nag.Entry) time.Time { return p.SendAt(e) }, people, now)
	rows := map[string]*nagCleanRow{}
	groups := map[string]map[string]bool{}
	for _, dm := range c.DMs {
		rows[dm.Login] = &nagCleanRow{Login: dm.Login, Lines: dm.Lines + dm.More}
	}
	for _, e := range entries {
		r := rows[e.Recipient]
		if r == nil || e.Suppressed != "" || e.Court != "reviewer" {
			continue
		}
		if e.Role != "routed" && e.Role != "backup" {
			r.ReRev++
			continue
		}
		g := e.Group
		if g == "" {
			g = e.PRKey()
		}
		if groups[e.Recipient] == nil {
			groups[e.Recipient] = map[string]bool{}
		}
		if !groups[e.Recipient][g] {
			groups[e.Recipient][g] = true
			r.Groups++
			r.Units += e.Units
		}
	}
	for _, l := range sortedKeys(rows) {
		r := rows[l]
		r.NewToday, r.Cap = p.NewToday[l], nag.RoutedCap
		r.Target, r.Done = p.Router.Target(l), float64(p.Router.Reviewed[l])
		r.Owes = r.Target - float64(p.Router.Reviewed[l]+p.Handed[l])
		c.People = append(c.People, *r)
	}
	return c, nil
}

type nagBoostRow struct {
	Login, Label, Paths string
	Weight              float64
}

func boostRows(bs []nag.Boost) []nagBoostRow {
	var out []nagBoostRow
	for _, b := range bs {
		out = append(out, nagBoostRow{Login: b.Login, Label: b.Label, Paths: strings.Join(b.Paths, " "), Weight: b.Weight})
	}
	return out
}

// nagAreaRow is one person's routings in one repo area, 28 days: the per-area view a learned boost would need.
type nagAreaRow struct {
	Login, Area, Median   string
	Routed, Acted, Missed int
}

type nagPerson struct {
	Login                   string
	Reviewer, Author, Total int
	Owes, Target            float64
	InPool                  bool
	Reviews28, Routed, Cap  int
	NoSlack                 bool
	Lines                   []nagLine
}

type nagCompare struct{ Label, Reviews, Plan string }

type nagHeld struct{ PR, URL, Why, Waiting, When, Status, Group string }

// nagGroupRow is one multi-PR group in this plan, its size, and who has its PRs.
type nagGroupRow struct {
	Label, PRs, With, Size string
	Lines, Units           int
}

type nagCount struct {
	Name  string
	Count int
}

type nagPoolRow struct {
	Login             string
	Reviews, Authored int
	Target            float64
	Repos             string
}

type nagPageData struct {
	Mode, ModeWhy, AsOf, Gate, Generated string
	SendsNothing, GateOpen               bool
	StaleRepos                           []string
	Told, Routed, Authors, Held, NotDue  int
	Compare                              []nagCompare
	Gini, Busiest                        string // the last 28 days' load, with no plan counterpart
	People                               []nagPerson
	HeldBack                             []nagHeld
	HeldFor                              []nagHeldFor // held for older work today
	Away                                 []nagAway
	Nags                                 []nagDM
	Pool                                 []nagPoolRow
	Excluded                             []nagCount
	Even                                 float64
	Groups                               []nagGroupRow
	Misses                               []nagMissRow
	MissMode                             string
	Authored                             []nagAuthoredRow
	Declines                             []nagDecline
	Acks                                 []nagAck
	Asks                                 []nagAskRow
	Older                                []nagOlderRow
	AuthoredGate                         bool
	ReviewsOn                            bool   // the #reviews gate is configured
	ReviewsClosed, ReviewsSince          string // why it plans nothing ("" open); its start date
	Reader                               *nagReader
	TeamReaders                          []*nagReader // NAG_TEAM_CHANNELS: one per team channel
	Clean                                nagClean
	Boosts                               []nagBoostRow
	BoostsErr                            string
	Areas                                []nagAreaRow
	SmallLines, MediumLines              int

	// Holidays is NAG_HOLIDAYS, HolidayToday today's date in New York when it is one of them: no DM of
	// any kind goes out on a holiday (each person's local date; a holiday is a Saturday to the nag).
	Holidays     []string
	HolidayToday string
}

// nagReader is the #reviews reader's status line.
type nagReader struct {
	Name                       string // a team channel's tag ("#team-platform"); "" for #reviews
	Closed                     string // a team channel: why its rotation plans nothing now; "" open
	Fresh                      bool
	LastOK, LastErr, LastErrAt string
	Count                      string // "12 PRs in reviews_posted, 9 since the start date"
}

// handleNagPage is the shadow plan as a page: who would be told what if the nag sent now. It plans from the
// database with the Planner's shadow assumptions and never builds a Tick, so it can't send or write nag_plan.
func (s *Server) handleNagPage(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s.nagPageMu.Lock()
	if s.nagPageHTML == nil || now.Sub(s.nagPageAt) >= nagPageTTL {
		html, err := s.renderNagPage(now)
		if err != nil {
			s.nagPageMu.Unlock()
			log.Printf("nag page: %v", err)
			http.Error(w, "internal error", 500)
			return
		}
		s.nagPageHTML, s.nagPageAt = html, now
	}
	html := s.nagPageHTML
	s.nagPageMu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(html)
}

func (s *Server) renderNagPage(now time.Time) ([]byte, error) {
	d, err := s.nagPage(now)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "nag", d); err != nil {
		return nil, fmt.Errorf("render: %w", err)
	}
	return b.Bytes(), nil
}

func (s *Server) nagPage(now time.Time) (*nagPageData, error) {
	mode, why := s.nagMode()
	gate := s.freshness(now)
	d := &nagPageData{Mode: mode.String(), ModeWhy: why, SendsNothing: mode <= nag.Shadow, GateOpen: gate.Open,
		Gate: gate.Reason, Generated: now.UTC().Format("2006-01-02 15:04 UTC"), Holidays: offday.Holidays()}
	if ny := now.In(nyLoc()); offday.IsHoliday(ny) {
		d.HolidayToday = ny.Format("Mon 2006-01-02")
	}

	synced, err := s.store.ListSyncStates()
	if err != nil {
		return nil, err
	}
	var asOf time.Time
	for _, at := range synced {
		if t := parseTime(at); t.After(asOf) {
			asOf = t
		}
	}
	if !asOf.IsZero() {
		d.AsOf = asOf.UTC().Format("2006-01-02 15:04 UTC")
	}
	for _, repo := range s.policyRepos {
		if t := parseTime(synced[repo]); t.IsZero() || now.Sub(t) >= nag.MaxStaleness {
			d.StaleRepos = append(d.StaleRepos, stats.ShortRepo(repo))
		}
	}

	people, err := s.nagPeople()
	if err != nil {
		return nil, err
	}
	p, prs, err := s.planner(now, nag.Shadow, gate.TierKnown, people)
	var closed *gateClosed
	if errors.As(err, &closed) {
		d.ReviewsClosed = closed.why // plans nothing; the pool and load below still show
	} else if err != nil {
		return nil, err
	}
	if s.posted != nil {
		d.ReviewsOn = true
		if !s.posted.since.IsZero() {
			d.ReviewsSince = s.posted.since.In(nyLoc()).Format("2006-01-02 15:04 MST")
		}
	}
	if r := s.reviewsReader; r != nil {
		st := r.Status()
		fresh, _ := r.Fresh(now)
		d.Reader = &nagReader{Fresh: fresh, LastErr: st.LastErr,
			Count: fmt.Sprintf("%s in reviews_posted, %d since the start date", pluralize(st.PRs, "PR"), st.SinceStart)}
		if !st.LastOK.IsZero() {
			d.Reader.LastOK = st.LastOK.UTC().Format("2006-01-02 15:04 UTC")
		}
		if !st.LastErrAt.IsZero() {
			d.Reader.LastErrAt = st.LastErrAt.UTC().Format("2006-01-02 15:04 UTC")
		}
	}
	if s.teams != nil {
		since := "unset"
		if !s.teams.since.IsZero() {
			since = s.teams.since.In(nyLoc()).Format("2006-01-02 15:04 MST")
		}
		for _, tc := range s.teams.channels {
			r := s.teams.readers[tc.Channel]
			nr := &nagReader{Name: tc.Tag, Count: fmt.Sprintf("team %s, from %s", tc.Team, since)}
			if r != nil {
				st := r.Status()
				nr.Fresh, _ = r.Fresh(now)
				nr.LastErr = st.LastErr
				nr.Count = fmt.Sprintf("%s in team_posted, team %s, from %s", pluralize(st.PRs, "PR"), tc.Team, since)
				if !st.LastOK.IsZero() {
					nr.LastOK = st.LastOK.UTC().Format("2006-01-02 15:04 UTC")
				}
				if !st.LastErrAt.IsZero() {
					nr.LastErrAt = st.LastErrAt.UTC().Format("2006-01-02 15:04 UTC")
				}
			}
			if !nr.Fresh {
				nr.Closed = "its rotation plans nothing until a fresh read"
			}
			d.TeamReaders = append(d.TeamReaders, nr)
		}
	}
	p.Shadow = true
	entries := p.Plan(prs)
	rt := p.Router
	d.Even = rt.Even()
	authorOf := map[string]string{}
	for _, pr := range prs {
		authorOf[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)] = pr.Facts.Author
	}

	// When each line fires: the tick's own decision today if it made one, else the recipient's next send slot.
	sendTimes, err := s.store.NagSendTimes(now.Add(-36 * time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	sendAt := func(e nag.Entry) time.Time {
		day := now.In(nag.Location(people[e.Recipient].TZ)).Format("2006-01-02")
		if at := parseTime(sendTimes[e.Recipient+"|"+e.PRKey()+"|"+day]); !at.IsZero() {
			return at
		}
		return p.SendAt(e)
	}
	var inMore map[string]string
	d.Nags, inMore = s.nagDMs(p, entries, sendAt, people, now)
	d.Clean, err = s.cleanStart(now, gate.TierKnown, people)
	if err != nil {
		return nil, err
	}
	d.Boosts, d.BoostsErr = boostRows(s.nagBoosts), s.nagBoostsErr
	d.SmallLines, d.MediumLines = nag.SmallLines, nag.MediumLines

	byPerson := map[string]*nagPerson{}
	groupRows, groupWith := map[string]*nagGroupRow{}, map[string]map[string]bool{}
	var groupOrder []string
	routed, authors, notDue := map[string]bool{}, map[string]bool{}, map[string]bool{}
	planLoad, planPairs := map[string]int{}, map[string]int{}
	for _, e := range entries {
		if strings.HasSuffix(e.Ask, ": "+e.Why) {
			e.Why = "" // the DM's words already say it
		}
		waiting := waitLabel(nag.WorkingHours(e.Since, now, nyLoc()))
		short := fmt.Sprintf("%s#%d", stats.ShortRepo(e.Repo), e.Number)
		group := ""
		if len(e.GroupPRs) > 1 {
			group = e.GroupLabel + ": " + strings.Join(e.GroupPRs, " ")
			gr := groupRows[e.Group]
			if gr == nil {
				gr = &nagGroupRow{Label: e.GroupLabel, PRs: strings.Join(e.GroupPRs, " "), Size: e.Size, Lines: e.Lines, Units: e.Units}
				groupRows[e.Group] = gr
				groupOrder = append(groupOrder, e.Group)
				groupWith[e.Group] = map[string]bool{}
			}
			if e.Court == "reviewer" {
				groupWith[e.Group][e.Recipient] = true
			}
		}
		if e.Recipient == "nobody" || (e.Court == "escalation") {
			h := nagHeld{PR: short, URL: e.URL, Why: e.Why, Waiting: waiting, Group: group}
			if e.Recipient == "nobody" {
				// The honest reason, dominant cause first: its headline is the status.
				h.Status, h.Why = heldStatus(e.Why)
			}
			if e.Court == "escalation" {
				h.When = whenLabel(sendAt(e), now) + " · " + e.Recipient
			}
			d.HeldBack = append(d.HeldBack, h)
			if e.Court != "escalation" {
				continue
			}
		}
		if e.Suppressed != "" && e.Suppressed != "not-due" {
			continue
		}
		pp := byPerson[e.Recipient]
		if pp == nil {
			pp = &nagPerson{Login: e.Recipient}
			byPerson[e.Recipient] = pp
		}
		if e.Suppressed == "not-due" {
			// In their routed count and owes, but nobody is told yet: listed, not counted as a message.
			if e.Role == "routed" || e.Role == "backup" {
				notDue[e.PRKey()] = true
			}
			at := sendAt(e)
			pp.Lines = append(pp.Lines, nagLine{PR: short, URL: e.URL, Tier: e.Tier, Ask: e.Ask, Waiting: waiting, Why: e.Why,
				NotDue: true, When: whenLabel(at, now), at: at, Group: group})
			continue
		}
		pp.Total++
		switch e.Court {
		case "reviewer":
			pp.Reviewer++
		case "author":
			pp.Author++
			authors[e.Recipient] = true
		}
		if e.Role == "routed" || e.Role == "backup" {
			routed[e.PRKey()] = true
			planLoad[e.Recipient]++
			planPairs[authorOf[e.PRKey()]+"|"+e.Recipient]++
		}
		at := sendAt(e)
		pp.Lines = append(pp.Lines, nagLine{PR: short, URL: e.URL, Tier: e.Tier, Ask: e.Ask, Waiting: waiting, Why: e.Why,
			When: whenLabel(at, now), Limit: inMore[e.Recipient+"|"+e.PRKey()], at: at, Group: group})
	}
	for _, g := range groupOrder {
		gr := groupRows[g]
		gr.With = strings.Join(sortedKeys(groupWith[g]), ", ")
		if gr.With == "" {
			gr.With = "nobody"
		}
		d.Groups = append(d.Groups, *gr)
	}
	d.Held, d.NotDue = len(d.HeldBack), len(notDue)
	d.HeldFor = heldForRows(p)
	d.Routed, d.Authors = len(routed), len(authors)
	inPool := map[string]bool{}
	pool := rt.Pool()
	for _, l := range pool {
		inPool[l] = true
	}
	for l, pp := range byPerson {
		pp.InPool = inPool[l]
		pp.Reviews28, pp.Target, pp.Routed, pp.Cap = rt.Reviewed[l], rt.Target(l), p.NewToday[l], nag.RoutedCap
		pp.Owes = pp.Target - float64(rt.Reviewed[l]+p.Handed[l])
		pp.NoSlack = people[l].SlackID == ""
		sort.SliceStable(pp.Lines, func(i, j int) bool {
			a, b := pp.Lines[i], pp.Lines[j]
			if !a.at.Equal(b.at) {
				return a.at.Before(b.at)
			}
			return a.Limit == "" && b.Limit != ""
		})
		d.People = append(d.People, *pp)
		if pp.Total > 0 {
			d.Told++
		}
	}
	sort.Slice(d.People, func(i, j int) bool {
		if d.People[i].Total != d.People[j].Total {
			return d.People[i].Total > d.People[j].Total
		}
		return d.People[i].Login < d.People[j].Login
	})

	// The last 28 days, and how much of this plan goes to that period's busiest five people and top 20 pairs.
	history, err := s.routerHistory(now, prs, nil)
	if err != nil {
		return nil, err
	}
	load, pairs := map[string]int{}, map[string]int{}
	for _, h := range history {
		for l, at := range h.Reviewers {
			if !at.Before(now.Add(-nag.LoadWindow)) && at.Before(now) {
				load[l]++
				pairs[h.Author+"|"+l]++
			}
		}
	}
	a := loadStats(load, pairs, pool, nag.LoadWindow.Hours()/24/7)
	planTotal := 0
	for _, n := range planLoad {
		planTotal += n
	}
	planShare := func(top map[string]bool, plan map[string]int) string {
		if planTotal == 0 {
			return "-"
		}
		n := 0
		for k, v := range plan {
			if top[k] {
				n += v
			}
		}
		return pct(float64(n) / float64(planTotal))
	}
	d.Compare = []nagCompare{
		{"28 days' top 5 reviewers", pct(a.top5), planShare(topKeys(load, 5), planLoad)},
		{"28 days' top 20 pairs", pct(a.pairs20), planShare(topKeys(pairs, 20), planPairs)},
	}
	d.Gini, d.Busiest = fmt.Sprintf("%.2f", a.gini), fmt.Sprintf("%.1f", a.busiest)

	for _, l := range pool {
		var repos []string
		for _, r := range rt.QualifiedRepos(l) {
			repos = append(repos, stats.ShortRepo(r))
		}
		d.Pool = append(d.Pool, nagPoolRow{Login: l, Reviews: rt.Reviews[l], Authored: rt.Authored[l],
			Target: rt.Target(l), Repos: strings.Join(repos, " ")})
	}
	rs, err := s.nagRoutings(now, now.AddDate(0, 0, -29), nag.Shadow, people)
	if err != nil {
		return nil, err
	}
	d.Misses, d.MissMode = missRows(rs, pool, now), "shadow: what would have happened"
	if d.Areas, err = s.areaRows(rs, now); err != nil {
		return nil, err
	}
	if mode >= nag.Redirect {
		d.MissMode = mode.String()
	}
	open, err := s.store.ListPRs()
	if err != nil {
		return nil, err
	}
	var posted *nag.Posted
	if s.posted != nil {
		if g, err := s.posted.load(now); err == nil {
			posted = &g
		}
	}
	d.Authored, d.AuthoredGate = authoredRows(open, s.inPolicy, posted, now), posted != nil

	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	d.Declines, d.Acks = declineRows(optouts), ackRows(optouts, now)
	ranges, err := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	d.Away = awayRows(optouts, ranges, people, now)
	if d.Asks, err = s.askRows(now, mode, people); err != nil {
		return nil, err
	}
	d.Older = olderRows(open, s.inPolicy, optouts, now)
	struck, excl := map[string]bool{}, map[string]int{}
	for _, o := range optouts {
		if o.Kind == "away" {
			struck[o.Login] = true
		} else if o.Kind != "silence" && o.Kind != "ack" { // per-PR marks: their person is still in the pool
			excl[o.Login+"|"+o.Kind]++
		}
	}
	for _, l := range rt.People() {
		if !inPool[l] && !struck[l] {
			d.Excluded = append(d.Excluded, nagCount{fmt.Sprintf("%s: under %d reviews in 90 days", l, nag.PoolMin), rt.Reviews[l]})
		}
	}
	for _, l := range sortedKeys(struck) {
		d.Excluded = append(d.Excluded, nagCount{l + ": struck", rt.Reviews[l]})
	}
	for _, k := range sortedKeys(excl) {
		d.Excluded = append(d.Excluded, nagCount{strings.Replace(k, "|", ": ", 1), excl[k]})
	}
	return d, nil
}

// topKeys is the n largest counts' keys, ties broken by key so the page is stable.
func topKeys(m map[string]int, n int) map[string]bool {
	keys := sortedKeys(m)
	sort.SliceStable(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] })
	out := map[string]bool{}
	for i := 0; i < n && i < len(keys); i++ {
		out[keys[i]] = true
	}
	return out
}

// firstDM is the lines that go out together in someone's next DM: those on the earliest day any of them is sent. A
// line that comes due after that day's slot waits for a later DM, and only its own line says when.
func firstDM(es []nag.Entry, at func(nag.Entry) time.Time, loc *time.Location) []nag.Entry {
	var first time.Time
	for _, e := range es {
		if t := at(e); first.IsZero() || t.Before(first) {
			first = t
		}
	}
	var out []nag.Entry
	for _, e := range es {
		if at(e).In(loc).Format("2006-01-02") == first.In(loc).Format("2006-01-02") {
			out = append(out, e)
		}
	}
	return out
}

type loadSummary struct{ gini, top5, pairs20, busiest float64 }

// loadStats is the review-load table's numbers for a set of per-person counts: Gini over the pool (and anyone
// else with reviews), the five busiest people's share, the 20 most frequent author-reviewer pairs' share, and
// the busiest person's PRs a week.
func loadStats(load, pairs map[string]int, pool []string, weeks float64) loadSummary {
	people := map[string]bool{}
	for _, l := range pool {
		people[l] = true
	}
	for l := range load {
		people[l] = true
	}
	var vals []float64
	var total float64
	for l := range people {
		vals = append(vals, float64(load[l]))
		total += float64(load[l])
	}
	var out loadSummary
	if total == 0 {
		return out
	}
	out.gini = gini(vals)
	sort.Sort(sort.Reverse(sort.Float64Slice(vals)))
	for i := 0; i < 5 && i < len(vals); i++ {
		out.top5 += vals[i] / total
	}
	out.busiest = vals[0] / weeks
	var pv []float64
	for _, v := range pairs {
		pv = append(pv, float64(v))
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(pv)))
	for i := 0; i < 20 && i < len(pv); i++ {
		out.pairs20 += pv[i] / total
	}
	return out
}

func gini(vals []float64) float64 {
	v := append([]float64(nil), vals...)
	sort.Float64s(v)
	var sum, acc float64
	n := float64(len(v))
	for i, x := range v {
		sum += x
		acc += (2*float64(i) - n + 1) * x
	}
	if sum == 0 {
		return 0
	}
	return acc / (n * sum)
}

func pct(f float64) string { return fmt.Sprintf("%.0f%%", math.Round(100*f)) }

func waitLabel(wh float64) string {
	if wh >= 8 {
		return fmt.Sprintf("%.1f d", wh/8)
	}
	return fmt.Sprintf("%.1f h", wh)
}

func nyLoc() *time.Location {
	loc, err := time.LoadLocation(nag.DefaultTZ)
	if err != nil {
		return time.UTC
	}
	return loc
}

// whenLabel is a send time as the page reads it: New York, 12-hour clock, past or future tense.
func whenLabel(at, now time.Time) string {
	t := at.In(nyLoc()).Format("Mon 3:04 PM") + " ET"
	if at.After(now) {
		return "would nag " + t
	}
	return "would have nagged " + t
}

var (
	slackLink = regexp.MustCompile(`<([^<>|]*)\|([^<>]*)>`)
	slackURL  = regexp.MustCompile(`<([^<>|]*)>`)
)

// slackPlain is a DM's Slack markup as plain text: links become their text, and Slack's escapes are undone so
// html/template escapes the result once.
func slackPlain(s string) string {
	s = slackLink.ReplaceAllString(s, "$2")
	s = slackURL.ReplaceAllString(s, "$1")
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s)
}
