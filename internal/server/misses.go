package server

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// nagRoutings is the miss stat's routings since since: every reviewer line a digest carried in the current mode's rows
// (shadow's would-have digests outside live), with what came of it from stats_prs and stats_reviews. A group is the
// nag's current group of the open PR; a PR no longer open counts on its own.
func (s *Server) nagRoutings(now, since time.Time, mode nag.Mode, people map[string]nag.Person) ([]nag.Routing, error) {
	rows, err := s.store.NagDigestRows(since.UTC().Format(time.RFC3339), mode.String())
	if err != nil {
		return nil, err
	}
	group, fate, err := s.nagFates(now, since)
	if err != nil {
		return nil, err
	}
	var drs []nag.DigestRow
	for _, r := range rows {
		drs = append(drs, nag.DigestRow{Login: stats.Canonical(r.Recipient), PR: fmt.Sprintf("%s#%d", r.Repo, r.Number),
			Day: r.Day, Role: r.Role, Mode: r.Mode, At: parseTime(r.At)})
	}
	loc := func(l string) *time.Location { return nag.Location(people[l].TZ) }
	return nag.Routings(drs, fate, group, now, loc), nil
}

// nagFates is what Routings needs besides the digest rows: each PR's routing group (the nag's current group of the
// open PR; a PR no longer open counts on its own) and its fate since since, from stats_prs, stats_reviews and
// nag_optouts.
func (s *Server) nagFates(now, since time.Time) (func(string) string, map[string]nag.PRFate, error) {
	open, err := s.store.ListPRs()
	if err != nil {
		return nil, nil, err
	}
	var policy []*db.PullRequest
	for _, pr := range open {
		if s.inPolicy(pr.Repo) {
			policy = append(policy, pr)
		}
	}
	posted, err := s.store.ListReviewsPosted()
	if err != nil {
		return nil, nil, err
	}
	groups := nagGroups(policy, posted)
	group := func(pr string) string {
		if g := groups[pr]; g.key != "" {
			return g.label + " " + g.key
		}
		return pr
	}
	sp, err := s.store.ListStatsPRs(since.Add(-60*24*time.Hour).UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, err
	}
	fate := map[string]nag.PRFate{}
	for _, p := range sp {
		f := nag.PRFate{Author: stats.Canonical(p.Author)}
		closed := p.MergedAt
		if closed == "" {
			closed = p.ClosedAt
		}
		f.ClosedAt = parseTime(closed)
		for _, r := range p.Reviews {
			login := stats.Canonical(r.Reviewer)
			if r.ReviewerKind != "human" || reviewsync.ReviewerKind(login, "") != "human" || (r.State == "COMMENTED" && !r.Commented) {
				continue // a comment review counts as acting only with a body or inline comments
			}
			f.Reviews = append(f.Reviews, nag.Review{Login: login, State: r.State, At: parseTime(r.SubmittedAt)})
		}
		fate[fmt.Sprintf("%s#%d", p.Repo, p.Number)] = f
	}
	// "I can't review this" (and "not me"): a decline before their next digest is not a miss.
	notMe, err := s.store.ListNagNotMe()
	if err != nil {
		return nil, nil, err
	}
	for _, o := range notMe {
		at := parseTime(o.At)
		if at.IsZero() {
			continue
		}
		f := fate[o.PR]
		if f.Declined == nil {
			f.Declined = map[string]time.Time{}
		}
		l := stats.Canonical(o.Login)
		if old, ok := f.Declined[l]; !ok || at.Before(old) {
			f.Declined[l] = at
		}
		fate[o.PR] = f
	}
	optouts, err := s.store.ListNagOptOuts(now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, nil, err
	}
	for _, o := range optouts {
		if o.Kind != "ack" {
			continue
		}
		f := fate[o.PR]
		if f.Acked == nil {
			f.Acked = map[string]time.Time{}
		}
		f.Acked[stats.Canonical(o.Login)] = parseTime(o.At)
		fate[o.PR] = f
	}
	return group, fate, nil
}

// nagMissRow is one pool member's line in /nag's Misses section.
type nagMissRow struct {
	Login    string
	D7, D28  nagMissWindow
	SortRate float64
}

type nagMissWindow struct {
	Routed, Acted, Missed, Resolved, Declined, Acked int
	Rate, Median                                     string
	Shadow                                           bool
}

func missWindow(st *nag.MissStat) nagMissWindow {
	if st == nil {
		return nagMissWindow{Rate: "-", Median: "-"}
	}
	w := nagMissWindow{Routed: st.Routed, Acted: st.Acted, Missed: st.Missed, Resolved: st.Resolved, Declined: st.Declined,
		Acked: st.Acked, Rate: "-", Median: "-", Shadow: st.Shadow}
	if st.MissRate >= 0 {
		w.Rate = pct(st.MissRate)
	}
	if st.MedianHours >= 0 {
		w.Median = fmt.Sprintf("%.1f h", st.MedianHours)
	}
	return w
}

// missRows is the Misses section: one row per pool member, the last 7 and 28 days, highest 28-day miss rate first.
func missRows(rs []nag.Routing, pool []string, now time.Time) []nagMissRow {
	d7 := nag.MissStats(rs, now.In(nyLoc()).AddDate(0, 0, -7).Format("2006-01-02"))
	d28 := nag.MissStats(rs, now.In(nyLoc()).AddDate(0, 0, -28).Format("2006-01-02"))
	var out []nagMissRow
	for _, l := range pool {
		r := nagMissRow{Login: l, D7: missWindow(d7[l]), D28: missWindow(d28[l]), SortRate: -1}
		if st := d28[l]; st != nil {
			r.SortRate = st.MissRate
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SortRate != out[j].SortRate {
			return out[i].SortRate > out[j].SortRate
		}
		return strings.ToLower(out[i].Login) < strings.ToLower(out[j].Login)
	})
	return out
}

// writeMissMetrics is the miss stat's series, over every digest nag_plan still holds in the current mode's rows.
func (s *Server) writeMissMetrics(b *strings.Builder, now time.Time) error {
	people, err := s.nagPeople()
	if err != nil {
		return err
	}
	mode, _ := s.nagMode()
	rs, err := s.nagRoutings(now, time.Time{}, mode, people)
	if err != nil {
		return err
	}
	routed, acted, missed, declined, acked := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	var hours []float64
	for _, r := range rs {
		routed[r.Login]++
		switch r.Outcome {
		case nag.Acted:
			acted[r.Login]++
			hours = append(hours, r.Hours)
		case nag.Missed:
			missed[r.Login]++
		case nag.Declined:
			declined[r.Login]++
		case nag.AckedOut:
			acked[r.Login]++
		}
	}
	for _, c := range []struct {
		name, help string
		m          map[string]int
	}{
		{"reviews_nag_routed_total", "PRs or groups in a reviewer's nag digest (shadow: would have been), per login", routed},
		{"reviews_nag_acted_total", "Digest routings the reviewer approved, requested changes on or left a comment review on before their next digest, per login", acted},
		{"reviews_nag_missed_total", "Digest routings with no approval or changes requested from the reviewer before their next digest (merged, closed or approved by someone else first counts as neither; a decline or an ack is not a miss), per login", missed},
		{"reviews_nag_acked_total", "Digest routings the reviewer acked (\"I'll review this\") and hasn't acted on yet, per login", acked},
		{"reviews_nag_declined_total", "Digest routings the reviewer declined (\"I can't review this\" or \"not me\") before their next digest, per login", declined},
	} {
		emitCounter(b, c.name, c.help)
		for _, l := range sortedKeys(c.m) {
			fmt.Fprintf(b, "%s{login=%q} %d\n", c.name, escapeLabel(l), c.m[l])
		}
	}
	fmt.Fprintf(b, "# HELP reviews_nag_time_to_act_hours Working hours from a nag digest to the reviewer's first review on it\n")
	fmt.Fprintf(b, "# TYPE reviews_nag_time_to_act_hours histogram\n")
	var sum float64
	for _, h := range hours {
		sum += h
	}
	for _, le := range []float64{1, 2, 4, 8, 16, 24, 40} {
		n := 0
		for _, h := range hours {
			if h <= le {
				n++
			}
		}
		fmt.Fprintf(b, "reviews_nag_time_to_act_hours_bucket{le=\"%g\"} %d\n", le, n)
	}
	fmt.Fprintf(b, "reviews_nag_time_to_act_hours_bucket{le=\"+Inf\"} %d\n", len(hours))
	fmt.Fprintf(b, "reviews_nag_time_to_act_hours_sum %g\n", sum)
	fmt.Fprintf(b, "reviews_nag_time_to_act_hours_count %d\n", len(hours))
	return nil
}

// areaRows is the per-person, per-area view of the last 28 days' routings (routed, acted, missed, median working
// hours to act, by repo and top-level directory), from the PRs' non-generated files in stats_prs. It is only shown:
// nothing learns weights from it.
func (s *Server) areaRows(rs []nag.Routing, now time.Time) ([]nagAreaRow, error) {
	sp, err := s.store.ListStatsPRs(now.AddDate(0, 0, -120).UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	areas := map[string][]string{}
	for _, p := range sp {
		seen := map[string]bool{}
		k := fmt.Sprintf("%s#%d", p.Repo, p.Number)
		for _, f := range p.Files {
			if a := nag.Area(p.Repo, f); !stats.Generated(f) && !seen[a] {
				seen[a] = true
				areas[k] = append(areas[k], a)
			}
		}
	}
	from := now.In(nyLoc()).AddDate(0, 0, -28).Format("2006-01-02")
	var out []nagAreaRow
	for _, a := range nag.AreaStats(rs, func(pr string) []string { return areas[pr] }, from) {
		r := nagAreaRow{Login: a.Login, Area: a.Area, Routed: a.Routed, Acted: a.Acted, Missed: a.Missed, Median: "-"}
		if a.MedianHours >= 0 {
			r.Median = fmt.Sprintf("%.1f h", a.MedianHours)
		}
		out = append(out, r)
	}
	return out, nil
}
