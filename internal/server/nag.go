package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	gosync "sync"
	"text/tabwriter"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

type nagStatus struct {
	At     string `json:"at"`
	Mode   string `json:"mode"`
	Why    string `json:"why,omitempty"`
	Gate   string `json:"gate,omitempty"`
	Rows   int    `json:"rows"`
	DMs    int    `json:"would_dm"`
	Sent   int    `json:"sent"`
	Trip   string `json:"tripped,omitempty"`
	Errors string `json:"error,omitempty"`
}

func (s *Server) nagLoop() {
	log.Printf("nag goroutine started (NAG_MODE=%s)", s.nagSettings.Mode)
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	// The first tick runs right away; the freshness gate keeps it from acting on rows left from before the restart.
	s.nagTick(time.Now())
	for range ticker.C {
		s.nagTick(time.Now())
	}
}

// nagMode fails closed: if the off switch or the trip can't be read, the nag is off for this tick.
func (s *Server) nagMode() (nag.Mode, string) {
	adminOff, err := s.store.GetConfig(nag.AdminOffKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nag.Off, "can't read the off switch: " + err.Error()
	}
	tripped, err := s.store.GetConfig(nag.TrippedKey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nag.Off, "can't read the circuit: " + err.Error()
	}
	return s.nagSettings.Effective(adminOff == "1", tripped != "", s.dm != nil)
}

// nagTick runs one planning pass. Nothing is planned or sent until the freshness gate opens.
func (s *Server) nagTick(now time.Time) nag.Result {
	mode, why := s.nagMode()
	st := nagStatus{At: now.UTC().Format(time.RFC3339), Mode: mode.String(), Why: why}
	defer func() {
		s.nagMu.Lock()
		s.nagLast = st
		s.nagMu.Unlock()
	}()
	// An "I'm away" range set in advance moves into nag_optouts once it starts, so every binary reads it as away: off
	// or on, so a rollback while the nag is off still reads it.
	if n, err := s.store.PromoteNagAwayRanges(now.UTC().Format(time.RFC3339)); err != nil {
		log.Printf("nag: away ranges: %v", err)
	} else if n > 0 {
		log.Printf("nag: %d away range(s) started", n)
	}
	if mode == nag.Off {
		return nag.Result{Mode: mode}
	}
	gate := s.freshness(now)
	if !gate.Open {
		st.Gate = gate.Reason
		return nag.Result{Mode: mode}
	}
	people, err := s.nagPeople()
	if err != nil {
		st.Errors = err.Error()
		log.Printf("nag: %v", err)
		return nag.Result{Mode: mode}
	}
	p, entries, err := s.nagPlan(now, mode, gate, people)
	if err != nil {
		st.Errors = err.Error()
		log.Printf("nag: plan: %v", err)
		return nag.Result{Mode: mode}
	}
	// Off and shadow never get a Slack client: a send there is impossible, not just checked against.
	var sender nag.Sender
	if mode >= nag.Digest {
		sender = s.dm
	}
	links := s.nagLinksAt(now)
	if mode == nag.Redirect {
		links.Secret = "" // whoever reads a redirected DM isn't the person its "not me" and mute links would opt out
	}
	t := &nag.Tick{
		Store: s.store, Sender: sender, Settings: s.nagSettings, Mode: mode, Now: now,
		RunID: fmt.Sprintf("%d", now.UnixNano()), People: people, Render: links.Render, RenderDM: dmRenderer(p, entries, links),
		Recheck: func() nag.Mode { m, _ := s.nagMode(); return m },
	}
	if s.nagReread != nil {
		t.Reread = s.nagReread
	}
	var fyi []string
	if open, err := s.store.ListPRs(); err == nil {
		fyi = append(fyi, OlderLine(len(olderRows(open, s.inPolicy, nil, now)), links.BaseURL))
	}
	fyi = append(fyi, HeldBackLines(entries, now, links.BaseURL)...) // each with its honest reason
	t.AdminFYI = strings.Join(fyi, "\n")
	res, err := t.Run(entries)
	if err != nil {
		st.Errors = err.Error()
		log.Printf("nag: %v", err)
	}
	st.Rows, st.DMs, st.Sent, st.Trip = res.Rows, res.WouldDM, res.Sent, res.Tripped
	if res.Rows > 0 || os.Getenv("NAG_VERBOSE") == "true" {
		log.Printf("nag: mode=%s rows=%d would_dm=%d sent=%d", mode, res.Rows, res.WouldDM, res.Sent)
	}
	return res
}

func (s *Server) freshness(now time.Time) nag.Gate {
	s.syncMu.Lock()
	full := s.fullSyncOK
	s.syncMu.Unlock()
	in := nag.GateInput{Now: now, FullSyncOK: full, PolicyRepos: s.policyRepos, RepoSynced: map[string]time.Time{}}
	if synced, err := s.store.ListSyncStates(); err == nil {
		for repo, at := range synced {
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				in.RepoSynced[repo] = t
			}
		}
	}
	if s.risk != nil && s.risk.path != "" {
		if st, err := os.Stat(s.risk.path); err == nil {
			in.TierRunAt = st.ModTime()
		}
	}
	return nag.CheckGate(in)
}

func (s *Server) nagPeople() (map[string]nag.Person, error) {
	mappings, err := s.store.ListSlackMappings()
	if err != nil {
		return nil, fmt.Errorf("slack mappings: %w", err)
	}
	// The person's own Slack timezone wins over the mapping's (which defaults to New York).
	s.slackCacheMu.RLock()
	slackTZ := map[string]string{}
	for _, u := range s.slackCache {
		slackTZ[u.ID] = u.TZ
	}
	s.slackCacheMu.RUnlock()
	people := map[string]nag.Person{}
	for _, m := range mappings {
		tz := m.Timezone
		if t := slackTZ[m.SlackUserID]; t != "" {
			tz = t
		}
		people[m.GithubUsername] = nag.Person{SlackID: m.SlackUserID, TZ: tz}
	}
	for login, m := range s.slackMappings {
		tz := m.TZ
		if t := slackTZ[m.SlackID]; t != "" && tz == "" {
			tz = t
		}
		if tz == "" {
			tz = people[login].TZ // the admin API's mapping's zone, if it has one
		}
		people[login] = nag.Person{SlackID: m.SlackID, TZ: tz}
	}
	// An old login's mapping serves the person only when their current login has none; the old login is never
	// told anything itself. In order, so of several old logins it is always the same one's.
	for _, old := range slices.Sorted(maps.Keys(people)) {
		if cur := stats.Canonical(old); cur != old {
			if people[cur].SlackID == "" {
				people[cur] = people[old]
			}
			delete(people, old)
		}
	}
	// GitHub ignores case in a login and the planner doesn't: a login that PRs have in another case than its Slack account
	// is the same person's.
	known, err := s.store.ListKnownAuthors()
	if err != nil {
		return nil, err
	}
	stored := slices.Sorted(maps.Keys(people))
	for _, k := range known {
		if k = stats.Canonical(k); people[k].SlackID != "" {
			continue
		}
		if i := slices.IndexFunc(stored, func(l string) bool { return strings.EqualFold(l, k) && people[l].SlackID != "" }); i >= 0 {
			people[k] = people[stored[i]]
		}
	}
	return people, nil
}

// truncatesPolicy is true when a policy repo had more open PRs than the sync fetched: that sync doesn't count.
func (s *Server) truncatesPolicy(truncated []string) bool {
	for _, r := range truncated {
		if s.inPolicy(r) {
			log.Printf("nag: %s truncated; sync not counted as full", r)
			return true
		}
	}
	return false
}

func (s *Server) inPolicy(repo string) bool {
	for _, r := range s.policyRepos {
		if r == repo {
			return true
		}
	}
	return false
}

// nagPlan runs the court and the router over the policy repos' open PRs.
func (s *Server) nagPlan(now time.Time, mode nag.Mode, gate nag.Gate, people map[string]nag.Person) (*nag.Planner, []nag.Entry, error) {
	p, prs, err := s.planner(now, mode, gate.TierKnown, people)
	if err != nil {
		return nil, nil, err
	}
	return p, p.Plan(prs), nil
}

// dmRenderer is the daily DM as the tick sends it: the review lists from this plan, the author
// section, and the link to the person's page. entries is the whole plan the tick runs over.
func dmRenderer(p *nag.Planner, entries []nag.Entry, links nag.Links) func(login string, shown, over []nag.Entry) string {
	return func(login string, shown, over []nag.Entry) string {
		return links.RenderDM(login, p.DMView(login, entries, shown, over))
	}
}

// planner builds the Planner and the open PRs it plans for, from what the database holds.
func (s *Server) planner(now time.Time, mode nag.Mode, tierKnown bool, people map[string]nag.Person) (*nag.Planner, []nag.PlanPR, error) {
	prs, err := s.store.ListPRs()
	if err != nil {
		return nil, nil, fmt.Errorf("list PRs: %w", err)
	}
	teams, err := s.store.ListTeamMemberships()
	if err != nil {
		return nil, nil, err
	}
	// The #reviews gate, read first: a team channel's PR that is in #reviews too routes as today. A closed gate plans
	// nothing, team rotations included, but the planner is still built so /nag can show the pool and say why.
	var gate nag.Posted
	var gateErr error
	if s.posted != nil {
		gate, gateErr = s.posted.load(now)
	}
	rot, err := s.rotationSet(now, prs, gate.At)
	if err != nil {
		return nil, nil, err
	}
	var policy, rotPRs []*db.PullRequest
	for _, pr := range prs {
		if rot.team[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)] != "" {
			rotPRs = append(rotPRs, pr) // the team's rotation, in any repo: never a #reviews batch
		} else if s.inPolicy(pr.Repo) {
			policy = append(policy, pr)
		}
	}
	postedRows, err := s.store.ListReviewsPosted()
	if err != nil {
		return nil, nil, err
	}
	groups := nagGroups(policy, postedRows)
	for k, g := range rot.groups() {
		groups[k] = g
	}
	spell := map[string]string{}
	for _, pr := range prs {
		spell[strings.ToLower(pr.Repo)] = pr.Repo
	}
	sizes, err := s.nagSizes(append(slices.Clone(policy), rotPRs...), postedRows, groups, rot.repos(spell)...)
	if err != nil {
		return nil, nil, err
	}
	var plan, rotPlan []nag.PlanPR
	for _, pr := range append(slices.Clone(policy), rotPRs...) {
		if pr.Facts == nil {
			continue
		}
		pp := nag.PlanPR{Repo: pr.Repo, Number: pr.Number, Title: pr.Title, URL: pr.URL, Draft: pr.Draft}
		pp.Rotation = rot.team[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)]
		g := groups[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)]
		pp.Group, pp.GroupLabel = g.key, g.label
		pp.Lines, pp.FileLines = sizes.lines(pp.Repo, pp.Number), sizes.files[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)]
		if err := json.Unmarshal([]byte(*pr.Facts), &pp.Facts); err != nil {
			log.Printf("nag: facts %s#%d: %v", pr.Repo, pr.Number, err)
			continue
		}
		aliasFacts(&pp.Facts)
		if err := s.withStatsReviews(&pp); err != nil {
			return nil, nil, err
		}
		if tierKnown {
			pp.Tier = s.risk.tier(pr.Repo, pr.Number)
		}
		if pp.Rotation != "" {
			rotPlan = append(rotPlan, pp)
		} else {
			plan = append(plan, pp)
		}
	}
	// The router's evidence is the policy repos' PRs, a policy-repo rotation PR included, as before.
	var routerOpen []nag.PlanPR
	routerOpen = append(routerOpen, plan...)
	for _, pp := range rotPlan {
		if s.inPolicy(pp.Repo) {
			routerOpen = append(routerOpen, pp)
		}
	}
	history, err := s.routerHistory(now, routerOpen, sizes)
	if err != nil {
		return nil, nil, err
	}
	// The #reviews gate: only PRs asked for in the channel since the start date are planned. Every open PR still
	// counts in the router's history and load above. Team rotation PRs passed their own channel's gate (rotationSet).
	if s.posted != nil {
		if gateErr != nil {
			plan, rotPlan = nil, nil // fail closed: no plan rather than the whole backlog
		} else {
			kept := plan[:0:0]
			for _, pp := range plan {
				if gate.Allows(fmt.Sprintf("%s#%d", pp.Repo, pp.Number)) {
					kept = append(kept, pp)
				}
			}
			plan = kept
		}
	}
	plan = append(plan, rotPlan...)
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, err
	}
	away, notMe, struck, silenced := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	acked := map[string]time.Time{}
	// "I'm away" set in advance: from its first day a range is away, before the tick moves it into
	// nag_optouts; before it, nothing changes.
	ranges, err := s.store.ListNagAwayRanges(now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, err
	}
	nowS := now.UTC().Format(time.RFC3339)
	for _, r := range ranges {
		if r.Start <= nowS {
			l := stats.Canonical(r.Login)
			away[l], struck[l] = true, true
		}
	}
	for _, o := range optouts {
		o.Login = stats.Canonical(o.Login)
		if o.Kind == "notme" {
			notMe[o.PR+"|"+o.Login] = true
		} else if o.Kind == "silence" {
			silenced[o.PR+"|"+o.Login] = true // one PR's "open too long" line, not its author
		} else if o.Kind == "ack" {
			acked[o.PR+"|"+o.Login] = parseTime(o.At) // "I'll review this": stays with them
		} else {
			away[o.Login] = true
		}
		if o.Kind == "away" {
			struck[o.Login] = true
		}
	}
	listings, err := s.store.NagListings(now.AddDate(0, 0, -30).UTC().Format(time.RFC3339), mode.String())
	if err != nil {
		return nil, nil, err
	}
	listings = aliasListings(listings)
	roleDays, err := s.store.NagRoleDays(now.AddDate(0, 0, -30).UTC().Format(time.RFC3339), mode.String())
	if err != nil {
		return nil, nil, err
	}
	roleDays = aliasRoleDays(roleDays)
	assigned, assignedAt, err := s.store.NagAssignments(mode.String())
	if err != nil {
		return nil, nil, err
	}
	assigned = aliasListings(assigned)
	assignedAt = aliasRoleTimes(assignedAt)
	groupReviews, err := s.closedGroupReviews(plan, sizes)
	if err != nil {
		return nil, nil, err
	}
	earlier, stackOf, stackKeys, err := s.earlierReviews(now, plan, sizes, rot.repos(spell)...)
	if err != nil {
		return nil, nil, err
	}
	storedAsks, err := s.store.ListNagAsks()
	if err != nil {
		return nil, nil, err
	}
	var asks []nag.Ask
	for _, a := range storedAsks {
		asks = append(asks, nag.Ask{Asker: stats.Canonical(a.Asker), Askee: stats.Canonical(a.Askee), PR: a.PR, At: parseTime(a.At)})
	}
	askDays, err := s.store.NagAskDays(mode.String())
	if err != nil {
		return nil, nil, err
	}
	askDays = aliasListings(askDays)
	for team, members := range teams {
		for i, m := range members {
			members[i] = stats.Canonical(m)
		}
		teams[team] = members
	}
	rotations, err := s.rotations(now, rot, sizes, plan, roleDays)
	if err != nil {
		return nil, nil, err
	}
	rt := nag.NewRouter(now, history)
	rt.Strike(func(l string) bool { return struck[l] })
	rt.Boosts = s.nagBoosts // nil when NAG_BOOSTS is unset or can't be read (s.nagBoostsErr)
	prLines := func(pk string) int {
		repo, n, _ := strings.Cut(pk, "#")
		num, _ := strconv.Atoi(n)
		return sizes.lines(repo, num)
	}
	p := &nag.Planner{
		Now: now, Router: rt, People: people, Teams: teams, TeamsOff: s.nagSettings.TeamsOff,
		Rotations: rotations, Allowlist: s.nagSettings.Allowlist,
		Away: func(l string) bool { return away[l] }, NotMe: notMe, Silenced: silenced, Acked: acked, Listings: listings, RoleDays: roleDays, History: assigned, HistoryAt: assignedAt, GroupReviews: groupReviews,
		Asks: asks, AskDays: askDays, EarlierReviews: earlier, StackOf: stackOf, StackKeys: stackKeys,
		Admin: s.nagSettings.AdminLogin, OpenDays: s.nagThresholdDays, Cadence: s.nagSettings.Cadence, PRLines: prLines,
	}
	if gateErr != nil {
		return p, nil, gateErr
	}
	return p, plan, nil
}

// routerHistory is the router's evidence for the policy repos: every human-authored PR ready or merged in the
// last 90 days, and every open one, with its human reviews from stats_reviews, review_history and open PRs' facts.
func (s *Server) routerHistory(now time.Time, open []nag.PlanPR, sizes *nagSizes) ([]nag.HistoryPR, error) {
	since := now.Add(-nag.HistoryWindow).UTC().Format(time.RFC3339)
	byKey := map[string]*nag.HistoryPR{}
	skip := map[string]bool{} // bot-authored or draft in stats_prs
	var order []string
	bot := func(l string) bool { return reviewsync.ReviewerKind(l, "") != "human" }
	get := func(repo string, number int, author string) *nag.HistoryPR {
		author = stats.Canonical(author)
		key := fmt.Sprintf("%s#%d", repo, number)
		if skip[key] || bot(author) {
			return nil
		}
		h, ok := byKey[key]
		if !ok {
			h = &nag.HistoryPR{Repo: repo, Number: number, Author: author, Reviewers: map[string]time.Time{}}
			byKey[key] = h
			order = append(order, key)
		}
		return h
	}
	review := func(h *nag.HistoryPR, login string, at time.Time) {
		login = stats.Canonical(login)
		if h == nil || login == "" || login == h.Author || at.IsZero() || bot(login) {
			return
		}
		if old, ok := h.Reviewers[login]; !ok || at.Before(old) {
			h.Reviewers[login] = at
		}
	}
	stats, err := s.store.ListStatsPRs(since, now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	for _, p := range stats {
		human := p.AuthorKind == "human" || p.AuthorKind == "bridge"
		if !s.inPolicy(p.Repo) {
			continue
		}
		if p.Author == "" || !human || (p.Draft != nil && *p.Draft) {
			skip[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = true
			continue
		}
		h := get(p.Repo, p.Number, p.Author)
		if h == nil {
			continue
		}
		h.ReadyAt, h.MergedAt, h.Files = parseTime(p.ReadyAt), parseTime(p.MergedAt), p.Files
		for _, r := range p.Reviews {
			if r.ReviewerKind == "human" {
				review(h, r.Reviewer, parseTime(r.SubmittedAt))
			}
		}
	}
	rows, err := s.store.ListReviewHistory(since)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if !s.inPolicy(r.Repo) || r.Author == "" {
			continue
		}
		h := get(r.Repo, r.Number, r.Author)
		if h != nil && h.MergedAt.IsZero() {
			h.ReadyAt, h.MergedAt = parseTime(r.ReadyAt), parseTime(r.MergedAt)
			json.Unmarshal([]byte(r.Files), &h.Files)
		}
		review(h, r.Reviewer, parseTime(r.SubmittedAt))
	}
	for _, p := range open {
		if p.Draft || p.Facts.Author == "" || p.Facts.AuthorKind == "bot" || p.Facts.AuthorKind == "unknown-author" {
			continue
		}
		h := get(p.Repo, p.Number, p.Facts.Author)
		if h != nil && h.ReadyAt.IsZero() {
			h.ReadyAt = p.Facts.ReadyAt
			if h.ReadyAt.IsZero() {
				h.ReadyAt = p.Facts.CreatedAt
			}
			h.Files = p.Facts.Files
		}
		for _, r := range p.Facts.Reviews {
			review(h, r.Login, r.At)
		}
	}
	out := make([]nag.HistoryPR, 0, len(order))
	for _, k := range order {
		h := *byKey[k]
		if sizes != nil {
			h.Group, h.Lines = sizes.group[k], sizes.lines(h.Repo, h.Number)
		}
		out = append(out, h)
	}
	return out, nil
}

// setBoosts reads NAG_BOOSTS. Anything malformed sets the boosts aside, all of them, and says so in the log and on
// /nag: routing goes on without them, and nothing else about the nag changes.
func (s *Server) setBoosts(raw string) {
	bs, err := nag.ParseBoosts(raw)
	if err != nil {
		log.Printf("nag: %v; routing without boosts", err)
		s.nagBoosts, s.nagBoostsErr = nil, err.Error()
		return
	}
	s.nagBoosts, s.nagBoostsErr = bs, ""
	if len(bs) > 0 {
		log.Printf("nag: %d NAG_BOOSTS entries", len(bs))
	}
}

// nagSizes is what the nag knows of every policy-repo PR's size and review group, keyed "owner/repo#123".
type nagSizes struct {
	files  map[string]map[string]int // changed lines per non-generated file, from the stored Gitea rows
	exact  map[string]int            // lines from those files: generated files left out with today's stats.Generated
	stored map[string]int            // stats_prs.size_lines: the same, as the sync (or the seed) computed it then
	group  map[string]string         // the review group: ticket key, or "posted:<ts>"; "" on its own
	spell  map[string]string         // lower-cased repo -> the repo as the service spells it, for the repos read
}

// lines is a PR's changed lines without generated files: from its stored Gitea files where the mirror has them
// (since it began), else stats_prs.size_lines (the seed's count, under the generated-file list of its time), else 0.
func (z *nagSizes) lines(repo string, number int) int {
	if z == nil {
		return 0
	}
	k := fmt.Sprintf("%s#%d", repo, number)
	if n, ok := z.exact[k]; ok {
		return n
	}
	return z.stored[k]
}

// nagSizes reads every policy-repo PR's size and review group. Groups are the open plan's (nagGroups) and, for the
// rest, the same rule over what's stored: the ticket key in the title (pull_requests.ticket_key, else the mirror's
// title), else the #reviews message it shares with another PR. A PR with neither is its own group.
// extra is more repos to size (a team rotation's, outside the policy repos); their #reviews posts don't group.
func (s *Server) nagSizes(open []*db.PullRequest, posted []db.ReviewsPosted, openGroups map[string]nagGroup, extra ...string) (*nagSizes, error) {
	z := &nagSizes{files: map[string]map[string]int{}, exact: map[string]int{}, stored: map[string]int{}, group: map[string]string{},
		spell: map[string]string{}}
	repos := slices.Clone(s.policyRepos)
	for _, r := range extra {
		if !slices.Contains(repos, r) {
			repos = append(repos, r)
		}
	}
	for _, r := range repos {
		z.spell[strings.ToLower(r)] = r
	}
	stored, err := reviewsync.StoredPRs(s.store, repos)
	if err != nil {
		return nil, err
	}
	ticket := map[string]string{}
	for k, sp := range stored {
		own := map[string]int{}
		n := 0
		for f, l := range sp.FileLines {
			if !stats.Generated(f) {
				own[f] = l
				n += l
			}
		}
		if len(sp.FileLines) > 0 {
			z.files[k], z.exact[k] = own, n
		}
		if t := reviewsync.TicketKey(sp.Title); t != "" {
			ticket[k] = t
		}
	}
	rows, err := s.store.ListStatsPRs("", "9999")
	if err != nil {
		return nil, err
	}
	for _, p := range rows {
		if z.spell[strings.ToLower(p.Repo)] == p.Repo {
			z.stored[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = p.SizeLines
		}
	}
	for _, pr := range open {
		if pr.TicketKey != nil && *pr.TicketKey != "" {
			ticket[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)] = *pr.TicketKey
		}
	}
	// The #reviews reader stores repo names lower-cased: key them by the policy repo's own spelling.
	policyName := map[string]string{}
	for _, r := range s.policyRepos {
		policyName[strings.ToLower(r)] = r
	}
	byTS := map[string][]string{}
	for _, p := range posted {
		if repo, ok := policyName[strings.ToLower(p.Repo)]; ok {
			byTS[p.TS] = append(byTS[p.TS], fmt.Sprintf("%s#%d", repo, p.Number))
		}
	}
	for k, t := range ticket {
		z.group[k] = t
	}
	for ts, ks := range byTS {
		if len(ks) < 2 {
			continue
		}
		g := "posted:" + ts
		var tickets []string
		for _, k := range ks {
			if t := ticket[k]; t != "" && !slices.Contains(tickets, t) {
				tickets = append(tickets, t)
			}
		}
		if len(tickets) > 0 {
			slices.Sort(tickets)
			g = tickets[0]
		}
		for _, k := range ks {
			if z.group[k] == "" {
				z.group[k] = g
			}
		}
	}
	for k, g := range openGroups {
		z.group[k] = g.key
	}
	return z, nil
}

// postedGate is the #reviews gate's sources: reviews_posted, written by the channel reader, and
// NAG_REVIEWS_POSTED_FILE, re-read whenever its mtime changes, for a PR added by hand. A PR in both keeps its
// earlier time.
type postedGate struct {
	path   string // "": no file
	since  time.Time
	reader *reviewsposted.Reader // nil: no channel reader (NAG_REVIEWS_CHANNEL unset)
	store  *db.Store

	mu    gosync.Mutex
	mtime time.Time
	at    map[string]time.Time
}

// gateClosed is why the #reviews gate plans nothing this time.
type gateClosed struct{ why string }

func (e *gateClosed) Error() string { return "the #reviews gate plans nothing: " + e.why }

func (g *postedGate) load(now time.Time) (nag.Posted, error) {
	if g.reader == nil && g.path == "" {
		return nag.Posted{}, &gateClosed{"NAG_REVIEWS_SINCE is set, but neither NAG_REVIEWS_CHANNEL nor NAG_REVIEWS_POSTED_FILE is"}
	}
	if g.since.Year() >= 9999 {
		return nag.Posted{}, &gateClosed{"NAG_REVIEWS_SINCE can't be read (want 2006-01-02 or RFC 3339)"}
	}
	at := map[string]time.Time{}
	add := func(m map[string]time.Time) {
		for k, t := range m {
			k = strings.ToLower(k)
			if old, ok := at[k]; !ok || t.Before(old) {
				at[k] = t
			}
		}
	}
	if g.reader != nil {
		if ok, why := g.reader.Fresh(now); !ok {
			return nag.Posted{}, &gateClosed{why}
		}
		table, err := reviewsposted.Posted(g.store)
		if err != nil {
			return nag.Posted{}, &gateClosed{err.Error()}
		}
		add(table)
	}
	if g.path != "" {
		file, err := g.file()
		if err != nil {
			return nag.Posted{}, &gateClosed{err.Error()}
		}
		add(file)
	}
	return nag.Posted{Since: g.since, At: at}, nil
}

func (g *postedGate) file() (map[string]time.Time, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, err := os.Stat(g.path)
	if err != nil {
		return nil, fmt.Errorf("reviews-posted list: %w", err)
	}
	if g.at == nil || !st.ModTime().Equal(g.mtime) {
		f, err := os.Open(g.path)
		if err != nil {
			return nil, fmt.Errorf("reviews-posted list: %w", err)
		}
		at, err := nag.ParsePosted(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("reviews-posted list %s: %w", g.path, err)
		}
		g.at, g.mtime = at, st.ModTime()
	}
	return g.at, nil
}

func aliasFacts(f *nag.Facts) {
	f.Author = stats.Canonical(f.Author)
	reviews := f.Reviews[:0:0]
	for _, r := range f.Reviews {
		// Only a human's COMMENTED review is a comment review: the sync keeps the bridge app's own
		// reviews as COMMENTED under its login, and the person's Gitea review is already there under theirs.
		if r.State == "COMMENTED" && reviewsync.ReviewerKind(r.Login, "") != "human" {
			continue
		}
		if r.Login = stats.Canonical(r.Login); r.Login != f.Author {
			reviews = append(reviews, r)
		}
	}
	f.Reviews = reviews
	for _, as := range []*[]nag.Activity{&f.Comments, &f.RequestEvents, &f.Dismissed} {
		kept := (*as)[:0:0]
		for _, a := range *as {
			if a.Login = stats.Canonical(a.Login); a.Login != f.Author {
				kept = append(kept, a)
			}
		}
		*as = kept
	}
	requested := f.Requested[:0:0]
	for _, l := range f.Requested {
		if l = stats.Canonical(l); l != f.Author && !slices.Contains(requested, l) {
			requested = append(requested, l)
		}
	}
	f.Requested = requested
}

// withStatsReviews adds to a PR's court facts the human, non-author reviews stats_reviews has and the facts lack
// (otherwise /me could list a PR after its approval, which stats_reviews already had). The
// sync writes both from the same rows, but a sync that doesn't complete for a repo stores its stats and leaves the
// open PRs' facts as they were; the court should never trail what the service already knows. A comment review counts
// only with a body or inline comments.
func (s *Server) withStatsReviews(pp *nag.PlanPR) error {
	stored, err := s.store.ListStatsReviews(pp.Repo, pp.Number)
	if err != nil {
		return err
	}
	added := false
	for _, r := range stored {
		login := stats.Canonical(r.Reviewer)
		at := parseTime(r.SubmittedAt)
		if r.ReviewerKind != "human" || login == "" || login == pp.Facts.Author || at.IsZero() || (r.State == "COMMENTED" && !r.Commented) {
			continue
		}
		have := false
		for _, f := range pp.Facts.Reviews {
			if f.Login == login && f.State == r.State && absDur(f.At.Sub(at)) <= 2*time.Minute {
				have = true
				break
			}
		}
		if !have {
			pp.Facts.Reviews = append(pp.Facts.Reviews, nag.Review{Login: login, State: r.State, At: at})
			added = true
		}
	}
	if added {
		sort.SliceStable(pp.Facts.Reviews, func(i, j int) bool { return pp.Facts.Reviews[i].At.Before(pp.Facts.Reviews[j].At) })
	}
	return nil
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// aliasListings re-keys "owner/repo#123|login" listings to each login's LOGIN_ALIASES target, merging the days.
func aliasListings(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, days := range in {
		i := strings.LastIndexByte(k, '|')
		if i < 0 {
			out[k] = append(out[k], days...)
			continue
		}
		key := k[:i+1] + stats.Canonical(k[i+1:])
		out[key] = append(out[key], days...)
	}
	for k, days := range out {
		slices.Sort(days)
		out[k] = slices.Compact(days) // oldest first, as NagListings returns them
	}
	return out
}

// aliasRoleTimes re-keys "owner/repo#123|login|day" times to each login's LOGIN_ALIASES target, keeping the latest.
func aliasRoleTimes(in map[string]time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(in))
	for k, at := range in {
		pr, rest, ok := strings.Cut(k, "|")
		login, day, ok2 := strings.Cut(rest, "|")
		if ok && ok2 {
			k = pr + "|" + stats.Canonical(login) + "|" + day
		}
		if at.After(out[k]) {
			out[k] = at
		}
	}
	return out
}

// closedGroupReviews is, per batch of the open plan ("group:ABC-123"), the human reviews on its PRs that have
// merged or closed since (stats_prs, the last 90 days): a review on any PR of a batch takes it out of the reviewer's
// lists, even after that PR merged.
func (s *Server) closedGroupReviews(open []nag.PlanPR, sizes *nagSizes) (map[string][]nag.Review, error) {
	if sizes == nil {
		return nil, nil
	}
	// groups is each open batch's group by its ticket alone (batchBase): a rotation batch ("XYZ-820@platform") gets the
	// reviews of its ticket's closed PRs, which merged history groups as "XYZ-820".
	inPlan, groups := map[string]bool{}, map[string][]string{}
	for _, pp := range open {
		inPlan[fmt.Sprintf("%s#%d", pp.Repo, pp.Number)] = true
		if pp.Group != "" && !slices.Contains(groups[batchBase(pp.Group)], pp.Group) {
			groups[batchBase(pp.Group)] = append(groups[batchBase(pp.Group)], pp.Group)
		}
	}
	rows, err := s.store.ListStatsPRs(time.Now().AddDate(0, 0, -90).UTC().Format(time.RFC3339), "9999")
	if err != nil {
		return nil, err
	}
	out := map[string][]nag.Review{}
	for _, p := range rows {
		k := fmt.Sprintf("%s#%d", p.Repo, p.Number)
		g := sizes.group[k]
		if inPlan[k] || g == "" || len(groups[batchBase(g)]) == 0 {
			continue
		}
		for _, r := range p.Reviews {
			if r.ReviewerKind == "human" && reviewsync.ReviewerKind(r.Reviewer, "") == "human" {
				for _, og := range groups[batchBase(g)] {
					out["group:"+og] = append(out["group:"+og], nag.Review{Login: stats.Canonical(r.Reviewer), State: r.State, At: parseTime(r.SubmittedAt)})
				}
			}
		}
	}
	return out, nil
}

// aliasRoleDays is aliasListings for "owner/repo#123|login|role" keys.
func aliasRoleDays(in map[string][]string) map[string][]string {
	out := make(map[string][]string, len(in))
	for k, days := range in {
		pr, rest, ok := strings.Cut(k, "|")
		login, role, ok2 := strings.Cut(rest, "|")
		if ok && ok2 {
			k = pr + "|" + stats.Canonical(login) + "|" + role
		}
		out[k] = append(out[k], days...)
	}
	for k, days := range out {
		slices.Sort(days)
		out[k] = slices.Compact(days)
	}
	return out
}

type nagGroup struct{ key, label string }

// nagGroups is the review groups the nag routes by, keyed "owner/repo#123": the main page's ticket groups
// (groupByTicket over pull_requests.ticket_key), and PRs with no ticket key that were first posted in the same
// #reviews message (reviews_posted.ts) as another. Such a PR joins a ticket group posted in that message if there is
// one, else the message's PRs form a "No ticket" group. A PR with a ticket key never changes group.
func nagGroups(prs []*db.PullRequest, posted []db.ReviewsPosted) map[string]nagGroup {
	out := map[string]nagGroup{}
	ticketOf := map[string]string{}
	for _, g := range groupByTicket(prs) {
		for _, pr := range g.PRs {
			if pr.TicketKey != nil && *pr.TicketKey == g.TicketKey {
				k := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
				out[k] = nagGroup{key: g.TicketKey, label: g.TicketKey}
				ticketOf[strings.ToLower(k)] = g.TicketKey
			}
		}
	}
	tsOf := map[string]string{}
	for _, p := range posted {
		tsOf[fmt.Sprintf("%s#%d", strings.ToLower(p.Repo), p.Number)] = p.TS
	}
	byTS := map[string][]*db.PullRequest{}
	for _, pr := range prs {
		if ts := tsOf[strings.ToLower(fmt.Sprintf("%s#%d", pr.Repo, pr.Number))]; ts != "" {
			byTS[ts] = append(byTS[ts], pr)
		}
	}
	for ts, ms := range byTS {
		if len(ms) < 2 {
			continue
		}
		var tickets []string
		for _, pr := range ms {
			if t := ticketOf[strings.ToLower(fmt.Sprintf("%s#%d", pr.Repo, pr.Number))]; t != "" && !slices.Contains(tickets, t) {
				tickets = append(tickets, t)
			}
		}
		slices.Sort(tickets)
		g := nagGroup{key: "posted:" + ts, label: "No ticket"}
		if len(tickets) > 0 {
			g = nagGroup{key: tickets[0], label: tickets[0]}
		}
		for _, pr := range ms {
			k := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
			if _, ticketed := out[k]; !ticketed {
				out[k] = g
			}
		}
	}
	return out
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// rereadFrom re-reads the PRs about to be told and reports those that closed, went draft, or changed court.
func (s *Server) rereadFrom(fetch func([]string) (map[string]reviewsync.Fresh, error)) func([]nag.Entry) (map[string]bool, error) {
	return func(es []nag.Entry) (map[string]bool, error) {
		prs, err := s.store.ListPRs()
		if err != nil {
			return nil, err
		}
		before := map[string]nag.Court{}
		for _, pr := range prs {
			var f nag.Facts
			if pr.Facts != nil && json.Unmarshal([]byte(*pr.Facts), &f) == nil {
				before[fmt.Sprintf("%s#%d", pr.Repo, pr.Number)] = nag.CourtOf(pr.Title, pr.Draft, f)
			}
		}
		seen := map[string]bool{}
		var keys []string
		for _, e := range es {
			if !seen[e.PRKey()] {
				seen[e.PRKey()] = true
				keys = append(keys, e.PRKey())
			}
		}
		fresh, err := fetch(keys)
		if err != nil {
			return nil, err
		}
		changed := map[string]bool{}
		for _, k := range keys {
			f, ok := fresh[k]
			if !ok || !f.Open {
				changed[k] = true
				continue
			}
			now := nag.CourtOf(f.Title, f.Draft, f.Facts)
			old := before[k]
			if now.Whose != old.Whose || now.State != old.State || strings.Join(now.People, ",") != strings.Join(old.People, ",") {
				changed[k] = true
			}
		}
		return changed, nil
	}
}

// handleNagPlan is the dry run the admin reviews: mode, gate, last tick, and the last 24h of decisions.
func (s *Server) handleNagPlan(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListNagPlan(time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("nag plan: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	mode, why := s.nagMode()
	s.nagMu.Lock()
	last := s.nagLast
	s.nagMu.Unlock()
	tripped, _ := s.store.GetConfig(nag.TrippedKey)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "mode: %s (requested %s)", mode, s.nagSettings.Mode)
	if why != "" {
		fmt.Fprintf(w, ", capped: %s", why)
	}
	fmt.Fprintln(w)
	if tripped != "" {
		fmt.Fprintf(w, "tripped: %s\n", tripped)
	}
	lastJSON, _ := json.Marshal(last)
	fmt.Fprintf(w, "last tick: %s\n\n", lastJSON)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "at\tday\trecipient\tpr\tcourt\trole\twould_send\tsuppressed_by\tsent\treason")
	for _, p := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s#%d\t%s\t%s\t%v\t%s\t%v\t%s\n", p.At, p.Day, p.Recipient, shortRepo(p.Repo),
			p.Number, p.Court, p.Role, p.WouldSend, p.SuppressedBy, p.Sent, p.Reason)
	}
	tw.Flush()
}

// handleAdminNag is the off switch: {"off": true} stops the nag on the next tick, {"clear_trip": true} un-trips it.
func (s *Server) handleAdminNag(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Off       *bool `json:"off"`
		ClearTrip bool  `json:"clear_trip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	if body.Off != nil {
		v := "0"
		if *body.Off {
			v = "1"
		}
		if err := s.store.SetConfig(nag.AdminOffKey, v); err != nil {
			http.Error(w, "internal error", 500)
			return
		}
		log.Printf("nag: admin off switch = %s", v)
	}
	if body.ClearTrip {
		if err := s.store.SetConfig(nag.TrippedKey, ""); err != nil {
			http.Error(w, "internal error", 500)
			return
		}
		log.Printf("nag: circuit cleared by admin")
	}
	w.WriteHeader(204)
}

func nagModeLabel(s *Server) string {
	mode, why := s.nagMode()
	if why != "" {
		return fmt.Sprintf("mode: %s (requested %s; %s)", mode, s.nagSettings.Mode, why)
	}
	return fmt.Sprintf("mode: %s", mode)
}

func (s *Server) nagLinks() nag.Links { return s.nagLinksAt(time.Now()) }

func (s *Server) nagLinksAt(now time.Time) nag.Links {
	return nag.Links{BaseURL: s.publicURL, Secret: s.linkKey, Now: now}
}

var muteFor = map[string]time.Duration{"1d": 24 * time.Hour, "1w": 7 * 24 * time.Hour}

// handleNagOptOut serves the "not me" and mute links from a digest. GET only shows a confirm button, so Slack's
// link previews can't opt anyone out; POST records it.
func (s *Server) handleNagOptOut(w http.ResponseWriter, r *http.Request) {
	kind := strings.TrimPrefix(r.URL.Path, "/nag/")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", 400)
		return
	}
	login, pr, dur, sig := r.Form.Get("login"), r.Form.Get("pr"), r.Form.Get("for"), r.Form.Get("sig")
	until := r.Form.Get("until")
	param := pr
	if kind == "mute" {
		param = dur
		if _, ok := muteFor[dur]; !ok && dur != "always" {
			http.Error(w, "bad request", 400)
			return
		}
	}
	expires, err := time.Parse("2006-01-02", until)
	if login == "" || param == "" || err != nil || !s.nagLinks().Valid(sig, kind, login, param, until) {
		http.Error(w, "invalid link", 403)
		return
	}
	if time.Now().UTC().After(expires.Add(24 * time.Hour)) {
		http.Error(w, "this link has expired", 403)
		return
	}
	what := "Stop telling " + login + " about " + pr + " and pick someone else?"
	if kind == "mute" {
		what = "Mute review DMs to " + login + " for " + dur + "?"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodGet {
		fmt.Fprintf(w, `<!doctype html><meta name="viewport" content="width=device-width"><form method="post">
<p>%s</p><input type="hidden" name="login" value="%s"><input type="hidden" name="pr" value="%s">
<input type="hidden" name="for" value="%s"><input type="hidden" name="until" value="%s"><input type="hidden" name="sig" value="%s">
<button>Yes</button></form>`,
			template.HTMLEscapeString(what), template.HTMLEscapeString(login), template.HTMLEscapeString(pr),
			template.HTMLEscapeString(dur), template.HTMLEscapeString(until), template.HTMLEscapeString(sig))
		return
	}
	now := time.Now().UTC()
	o := db.NagOptOut{Login: login, PR: pr, Kind: kind, Until: forever, At: now.Format(time.RFC3339)}
	if kind == "mute" {
		o.PR = ""
		if d, ok := muteFor[dur]; ok {
			o.Until = now.Add(d).Format(time.RFC3339)
		}
	}
	if err := s.store.SetNagOptOut(o); err != nil {
		log.Printf("nag opt-out: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	log.Printf("nag: %s %s %s%s", kind, login, pr, dur)
	fmt.Fprint(w, "Done.")
}

const forever = "9999-12-31T00:00:00Z"

// handleAdminNagAway marks someone away (excluded from routing and DMs) or back.
func (s *Server) handleAdminNagAway(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Login string `json:"login"`
		Away  bool   `json:"away"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Login == "" {
		http.Error(w, "bad request", 400)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	until := now
	if body.Away {
		until = forever
	}
	if err := s.store.SetNagOptOut(db.NagOptOut{Login: body.Login, Kind: "away", Until: until, At: now}); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	w.WriteHeader(204)
}

// handleAdminNagAck is the admin's "they'll review this": the same "ack" mark /me's "I'll review this"
// writes, on PRs ("owner/repo#123") for login, so those batches stay with them until approved, merged or closed, or
// until the admin undoes it (ack false). It lives in the DB, so it holds across deploys.
func (s *Server) handleAdminNagAck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Login string   `json:"login"`
		PRs   []string `json:"prs"`
		Ack   bool     `json:"ack"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Login == "" || len(body.PRs) == 0 {
		http.Error(w, "bad request", 400)
		return
	}
	for _, pr := range body.PRs {
		repo, n, ok := strings.Cut(pr, "#")
		if num, err := strconv.Atoi(n); !ok || err != nil || num <= 0 || strings.Count(repo, "/") != 1 {
			http.Error(w, fmt.Sprintf("bad request: %q is not owner/repo#123", pr), 400)
			return
		}
	}
	login := stats.Canonical(body.Login)
	if body.Ack {
		at := time.Now().UTC().Format(time.RFC3339)
		for _, pr := range body.PRs {
			if err := s.store.SetNagOptOut(db.NagOptOut{Login: login, PR: pr, Kind: "ack", Until: forever, At: at}); err != nil {
				log.Printf("admin ack: %v", err)
				http.Error(w, "internal error", 500)
				return
			}
		}
	} else if err := s.store.DeleteNagMarks(login, "ack", body.PRs); err != nil {
		log.Printf("admin ack: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.invalidateNagPage()
	log.Printf("nag: admin set ack=%v for %s on %s", body.Ack, login, strings.Join(body.PRs, " "))
	w.WriteHeader(204)
}
