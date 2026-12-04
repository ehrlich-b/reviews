package server

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

const unassignedTeam = "_unassigned"

type teamMetrics struct {
	count      int
	byBucket   map[string]int
	additions  int
	deletions  int
	oldestAge  time.Duration
	ageSum     time.Duration
	ageSamples int
}

func newTeamMetrics() *teamMetrics {
	return &teamMetrics{byBucket: map[string]int{}}
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	prs, err := s.store.ListPRs()
	if err != nil {
		log.Printf("metrics: list PRs: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	teams, err := s.store.ListTeams()
	if err != nil {
		log.Printf("metrics: list teams: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	memberships, err := s.store.ListTeamMemberships()
	if err != nil {
		log.Printf("metrics: list memberships: %v", err)
		http.Error(w, "internal error", 500)
		return
	}

	authorTeams := map[string][]string{}
	for _, t := range teams {
		for _, m := range memberships[t] {
			authorTeams[m] = append(authorTeams[m], t)
		}
	}

	now := time.Now()
	stats := map[string]*teamMetrics{}
	getStats := func(team string) *teamMetrics {
		if s, ok := stats[team]; ok {
			return s
		}
		s := newTeamMetrics()
		stats[team] = s
		return s
	}

	for _, pr := range prs {
		prTeams := authorTeams[pr.Author]
		if len(prTeams) == 0 {
			prTeams = []string{unassignedTeam}
		}

		var age time.Duration
		hasAge := false
		if pr.CreatedAt != "" {
			if t, err := time.Parse(time.RFC3339, pr.CreatedAt); err == nil {
				age = now.Sub(t)
				hasAge = true
			}
		}

		for _, team := range prTeams {
			tm := getStats(team)
			tm.count++
			tm.byBucket[pr.TriageBucket]++
			tm.additions += pr.Additions
			tm.deletions += pr.Deletions
			if hasAge {
				if age > tm.oldestAge {
					tm.oldestAge = age
				}
				tm.ageSum += age
				tm.ageSamples++
			}
		}
	}

	// Make sure every team appears in the output, even if it has 0 PRs
	for _, t := range teams {
		if _, ok := stats[t]; !ok {
			stats[t] = newTeamMetrics()
		}
	}

	// Cumulative merged-PR counts, attributed to the author's team(s) the same
	// way the WIP gauges are. Throughput is derived in Grafana via rate()/increase().
	mergedByAuthor, err := s.store.MergedPRCountsByAuthor()
	if err != nil {
		log.Printf("metrics: merged counts: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	mergedByTeam := map[string]int{}
	for author, n := range mergedByAuthor {
		prTeams := authorTeams[author]
		if len(prTeams) == 0 {
			prTeams = []string{unassignedTeam}
		}
		for _, team := range prTeams {
			mergedByTeam[team] += n
		}
	}

	// Materialize a stats entry for any team that appears only in merged counts
	// (e.g. _unassigned merged authors when no open PR is unassigned), so the WIP
	// gauge loops below never index a nil *teamMetrics and panic.
	for name := range mergedByTeam {
		if _, ok := stats[name]; !ok {
			stats[name] = newTeamMetrics()
		}
	}

	teamNames := make([]string, 0, len(stats))
	for name := range stats {
		teamNames = append(teamNames, name)
	}
	sort.Strings(teamNames)

	var b strings.Builder
	emitGauge(&b, "reviews_wip_prs", "Number of open PRs in flight per team")
	for _, name := range teamNames {
		fmt.Fprintf(&b, "reviews_wip_prs{team=%q} %d\n", escapeLabel(name), stats[name].count)
	}

	emitGauge(&b, "reviews_wip_prs_by_bucket", "Open PRs per team broken down by triage bucket")
	buckets := []string{"needs_review", "author_court", "approved", "skipped"}
	for _, name := range teamNames {
		for _, bk := range buckets {
			fmt.Fprintf(&b, "reviews_wip_prs_by_bucket{team=%q,bucket=%q} %d\n",
				escapeLabel(name), bk, stats[name].byBucket[bk])
		}
	}

	emitGauge(&b, "reviews_wip_loc_additions", "Lines added across open PRs per team")
	for _, name := range teamNames {
		fmt.Fprintf(&b, "reviews_wip_loc_additions{team=%q} %d\n", escapeLabel(name), stats[name].additions)
	}

	emitGauge(&b, "reviews_wip_loc_deletions", "Lines deleted across open PRs per team")
	for _, name := range teamNames {
		fmt.Fprintf(&b, "reviews_wip_loc_deletions{team=%q} %d\n", escapeLabel(name), stats[name].deletions)
	}

	emitGauge(&b, "reviews_wip_pr_oldest_age_seconds", "Age of the oldest open PR per team in seconds")
	for _, name := range teamNames {
		fmt.Fprintf(&b, "reviews_wip_pr_oldest_age_seconds{team=%q} %d\n",
			escapeLabel(name), int64(stats[name].oldestAge.Seconds()))
	}

	emitGauge(&b, "reviews_wip_pr_avg_age_seconds", "Mean age of open PRs per team in seconds")
	for _, name := range teamNames {
		s := stats[name]
		var avg int64
		if s.ageSamples > 0 {
			avg = int64(s.ageSum.Seconds()) / int64(s.ageSamples)
		}
		fmt.Fprintf(&b, "reviews_wip_pr_avg_age_seconds{team=%q} %d\n", escapeLabel(name), avg)
	}

	emitCounter(&b, "reviews_merged_prs_total", "Cumulative PRs merged since tracking began, attributed to the author's team(s)")
	for _, name := range teamNames {
		fmt.Fprintf(&b, "reviews_merged_prs_total{team=%q} %d\n", escapeLabel(name), mergedByTeam[name])
	}

	// Merges in the last 1, 7 and 30 days by merge time, as gauges. increase() over the counter reads high for any
	// range that holds a jump in it (such as when the Gitea sync first stored the mirror's merges).
	emitGauge(&b, "reviews_merged_recent_prs", "PRs merged in the last N days (by GitHub's merge time), attributed to the author's team(s)")
	recent, teamSet := map[int]map[string]int{}, map[string]bool{}
	for _, name := range teamNames {
		teamSet[name] = true
	}
	for _, days := range []int{1, 7, 30} {
		byAuthor, err := s.store.MergedCountsByAuthorSince(now.AddDate(0, 0, -days).UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
		if err != nil {
			log.Printf("metrics: merged recent: %v", err)
			recent = nil
			break
		}
		recent[days] = map[string]int{}
		for author, n := range byAuthor {
			prTeams := authorTeams[author]
			if len(prTeams) == 0 {
				prTeams = []string{unassignedTeam}
			}
			for _, team := range prTeams {
				recent[days][team] += n
				teamSet[team] = true
			}
		}
	}
	if recent != nil {
		for _, days := range []int{1, 7, 30} {
			for _, name := range sortedKeys(teamSet) {
				fmt.Fprintf(&b, "reviews_merged_recent_prs{team=%q,days=\"%d\"} %d\n", escapeLabel(name), days, recent[days][name])
			}
		}
	}

	// New series. A failure here is logged and leaves the existing series intact.
	if err := s.writeReviewMetrics(&b, prs, now); err != nil {
		log.Printf("metrics: review metrics: %v", err)
	}
	if err := s.writeStatsMetrics(&b, now); err != nil {
		log.Printf("metrics: review-load metrics: %v", err)
	}
	if err := s.writeMissMetrics(&b, now); err != nil {
		log.Printf("metrics: nag miss metrics: %v", err)
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}

func emitGauge(b *strings.Builder, name, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s gauge\n", name)
}

func emitCounter(b *strings.Builder, name, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s counter\n", name)
}

// escapeLabel returns the label value with Prometheus-required escapes applied.
func escapeLabel(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}
