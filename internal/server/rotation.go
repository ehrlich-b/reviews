package server

import (
	"fmt"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/reviewsposted"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// Team channels (NAG_TEAM_CHANNELS): a team's own review channel, read exactly as #reviews is (the same
// reviewsposted.Reader, into team_posted), from its own start date (NAG_TEAM_CHANNELS_SINCE). A PR first posted there
// at or after that date, and never in #reviews, is the team's rotation PR, in any repo the sync sees.

// teamChannelState is the server's team channels and their readers.
type teamChannelState struct {
	channels []nag.TeamChannel
	since    time.Time
	readers  map[string]*reviewsposted.Reader // by channel ID
}

// startTeamReaders makes one reader per team channel and, with loop, starts each on its own ticker.
func (s *Server) startTeamReaders(chs []nag.TeamChannel, since time.Time, client reviewsposted.History, loop bool) {
	s.teams = &teamChannelState{channels: chs, since: since, readers: map[string]*reviewsposted.Reader{}}
	for _, tc := range chs {
		r := &reviewsposted.Reader{Store: db.TeamPostedStore{S: s.store, Channel: tc.Channel}, Name: tc.Tag,
			Channel: tc.Channel, Since: since, Orgs: s.orgs}
		if client != nil {
			r.Client = client
		}
		s.teams.readers[tc.Channel] = r
		if loop {
			go r.Loop(readerInterval) // its own ticker, like #reviews'
		}
	}
}

// rotationSet is which open PRs are a team's rotation PRs in this plan, and every PR (open or not) that counts as the
// team's rotation work.
type rotationSet struct {
	team   map[string]string               // open PR key (as pull_requests spells it) -> team
	rows   map[string][]db.TeamPosted      // team -> its channel's rows that count (since the start date, not in #reviews)
	closed map[string]string               // team channel tag -> why it plans nothing now
	tags   map[string]nag.TeamChannel      // team -> its channel
	open   map[string][]*db.PullRequest    // team -> its open rotation PRs
	at     map[string]map[string]time.Time // team -> lower-cased PR key -> first posted in the channel
	// stale is each lower-cased PR key posted since the start date in a team channel that plans nothing now (its
	// reader isn't fresh), and not in #reviews: the SLA split holds it as gate-closed, as #reviews' own.
	stale map[string]string
}

// rotationSet reads team_posted. inReviews is the #reviews gate's map (lower-cased keys, any time): a PR posted in
// #reviews too is cross-cutting and routes as today. A channel whose reader hasn't a fresh read plans none of its PRs
// (fail closed, as #reviews does); a PR posted in two team channels belongs to the earlier post.
func (s *Server) rotationSet(now time.Time, open []*db.PullRequest, inReviews map[string]time.Time) (rotationSet, error) {
	rs := rotationSet{team: map[string]string{}, rows: map[string][]db.TeamPosted{}, closed: map[string]string{},
		tags: map[string]nag.TeamChannel{}, open: map[string][]*db.PullRequest{}, at: map[string]map[string]time.Time{},
		stale: map[string]string{}}
	if s.teams == nil || len(s.teams.channels) == 0 {
		return rs, nil
	}
	all, err := s.store.ListTeamPosted()
	if err != nil {
		return rs, err
	}
	byChan := map[string]nag.TeamChannel{}
	for _, tc := range s.teams.channels {
		if s.teams.since.IsZero() || s.teams.since.Year() >= 9999 {
			rs.closed[tc.Tag] = "NAG_TEAM_CHANNELS_SINCE is unset or can't be read"
			continue
		}
		r := s.teams.readers[tc.Channel]
		if r == nil {
			rs.closed[tc.Tag] = "no reader"
			continue
		}
		if ok, why := r.Fresh(now); !ok {
			rs.closed[tc.Tag] = why
			continue
		}
		byChan[tc.Channel] = tc
		rs.tags[tc.Team] = tc
	}
	since := s.teams.since.UTC().Format(reviewsposted.TimeFormat)
	closedChan := map[string]string{}
	for _, tc := range s.teams.channels {
		if _, ok := byChan[tc.Channel]; !ok {
			closedChan[tc.Channel] = tc.Tag
		}
	}
	for _, row := range all {
		k := strings.ToLower(fmt.Sprintf("%s#%d", row.Repo, row.Number))
		if tag, ok := closedChan[row.Channel]; ok && row.FirstPostedAt >= since {
			if _, inRev := inReviews[k]; !inRev {
				rs.stale[k] = tag
			}
		}
	}
	owner := map[string]string{} // lower-cased PR key -> team of its earliest team post
	first := map[string]string{}
	for _, row := range all { // earliest first
		tc, ok := byChan[row.Channel]
		if !ok || row.FirstPostedAt < since {
			continue
		}
		k := strings.ToLower(fmt.Sprintf("%s#%d", row.Repo, row.Number))
		if _, ok := inReviews[k]; ok {
			continue // also in #reviews: cross-cutting, routes as today
		}
		if f, ok := first[k]; ok && f <= row.FirstPostedAt {
			continue
		}
		first[k], owner[k] = row.FirstPostedAt, tc.Team
	}
	for _, row := range all {
		tc, ok := byChan[row.Channel]
		k := strings.ToLower(fmt.Sprintf("%s#%d", row.Repo, row.Number))
		if !ok || owner[k] != tc.Team || row.FirstPostedAt != first[k] {
			continue
		}
		rs.rows[tc.Team] = append(rs.rows[tc.Team], row)
		if rs.at[tc.Team] == nil {
			rs.at[tc.Team] = map[string]time.Time{}
		}
		rs.at[tc.Team][k], _ = time.Parse(reviewsposted.TimeFormat, row.FirstPostedAt)
	}
	for _, pr := range open {
		k := fmt.Sprintf("%s#%d", pr.Repo, pr.Number)
		if t := owner[strings.ToLower(k)]; t != "" {
			rs.team[k] = t
			rs.open[t] = append(rs.open[t], pr)
		}
	}
	return rs, nil
}

// repos is every repo with a rotation PR, open or not, as pull_requests spells it when it has one.
func (rs rotationSet) repos(spell map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, rows := range rs.rows {
		for _, r := range rows {
			repo := r.Repo
			if sp, ok := spell[strings.ToLower(repo)]; ok {
				repo = sp
			}
			if !seen[repo] {
				seen[repo] = true
				out = append(out, repo)
			}
		}
	}
	return out
}

// rotationGroups is nagGroups over each team's open rotation PRs and its own channel's messages (the same ticket and
// message-group batching as #reviews), with the team on every key ("XYZ-820@platform"), so a rotation batch never
// mixes with a #reviews batch of the same ticket. Labels are unchanged.
func (rs rotationSet) groups() map[string]nagGroup {
	out := map[string]nagGroup{}
	for team, prs := range rs.open {
		for k, g := range nagGroups(prs, rs.rows[team]) {
			g.key += "@" + team
			out[k] = g
		}
	}
	return out
}

// rotations is each team's Rotation for the planner: its rotation work in LoadWindow, from what the service already
// holds. A batch (its group in sizes, else the PR) counts once per member, sized by the lines of its PRs that member
// reviewed (a human review in stats_reviews or the open PR's facts) or was routed (a routed or backup digest row,
// roleDays) in LoadWindow. Needing is the units of the team's batches first posted in LoadWindow.
func (s *Server) rotations(now time.Time, rs rotationSet, sizes *nagSizes, plan []nag.PlanPR, roleDays map[string][]string) (map[string]*nag.Rotation, error) {
	out := map[string]*nag.Rotation{}
	lo := now.Add(-nag.LoadWindow)
	loDay := lo.In(nyLoc()).Format("2006-01-02")
	author := map[string]string{} // lower-cased PR key -> its author: their own reviews aren't rotation work
	if len(rs.rows) > 0 {
		all, err := s.store.ListStatsPRs(lo.Add(-nag.HistoryWindow).UTC().Format(time.RFC3339), "9999")
		if err != nil {
			return nil, err
		}
		for _, sp := range all {
			author[strings.ToLower(fmt.Sprintf("%s#%d", sp.Repo, sp.Number))] = stats.Canonical(sp.Author)
		}
	}
	facts := map[string]nag.PlanPR{}
	for _, pp := range plan {
		facts[strings.ToLower(fmt.Sprintf("%s#%d", pp.Repo, pp.Number))] = pp
		author[strings.ToLower(fmt.Sprintf("%s#%d", pp.Repo, pp.Number))] = pp.Facts.Author
	}
	for team, tc := range rs.tags {
		r := &nag.Rotation{Team: team, Tag: tc.Tag, Done: map[string]int{}}
		need := map[string]int{}           // batch -> lines first posted in LoadWindow
		did := map[string]map[string]int{} // login -> batch -> lines
		for _, row := range rs.rows[team] {
			repo, num := row.Repo, row.Number
			k := fmt.Sprintf("%s#%d", repo, num)
			lk := strings.ToLower(k)
			if pp, ok := facts[lk]; ok {
				repo, k = pp.Repo, fmt.Sprintf("%s#%d", pp.Repo, pp.Number)
			} else if sp := sizes.spell[strings.ToLower(repo)]; sp != "" {
				repo, k = sp, fmt.Sprintf("%s#%d", sp, num)
			}
			lines := sizes.lines(repo, num)
			b := k
			if pp, ok := facts[lk]; ok && pp.Group != "" {
				b = "group:" + pp.Group
			} else if g := sizes.group[k]; g != "" {
				b = "group:" + g + "@" + team
			}
			if at := rs.at[team][lk]; !at.Before(lo) {
				need[b] += lines
			}
			who := map[string]bool{}
			stored, err := s.store.ListStatsReviews(repo, num)
			if err != nil {
				return nil, err
			}
			for _, sr := range stored {
				at := parseTime(sr.SubmittedAt)
				if sr.ReviewerKind == "human" && !at.Before(lo) && (sr.State != "COMMENTED" || sr.Commented) {
					who[stats.Canonical(sr.Reviewer)] = true
				}
			}
			if pp, ok := facts[lk]; ok {
				for _, rv := range pp.Facts.Reviews {
					if !rv.At.Before(lo) {
						who[rv.Login] = true
					}
				}
			}
			for key, days := range roleDays {
				rest, ok := strings.CutPrefix(key, k+"|")
				if !ok {
					continue
				}
				login, role, _ := strings.Cut(rest, "|")
				if role != "routed" && role != "backup" {
					continue
				}
				for _, d := range days {
					if d >= loDay {
						who[login] = true
					}
				}
			}
			delete(who, author[lk])
			for l := range who {
				if did[l] == nil {
					did[l] = map[string]int{}
				}
				did[l][b] += lines
			}
		}
		for _, lines := range need {
			r.Needing += nag.Units(lines)
		}
		for l, bs := range did {
			for _, lines := range bs {
				r.Done[l] += nag.Units(lines)
			}
		}
		out[team] = r
	}
	return out, nil
}
