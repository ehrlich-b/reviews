package server

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
)

// metricsWindow is how far back the merged-PR review metrics look.
const metricsWindow = 30 * 24 * time.Hour

var quantiles = []float64{0.5, 0.75, 0.9}

// quantile is the nearest-rank quantile of sorted values.
func quantile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

func emitQuantiles(b *strings.Builder, name, labels string, vals []float64) {
	sort.Float64s(vals)
	for _, q := range quantiles {
		fmt.Fprintf(b, "%s{%squantile=\"%g\"} %d\n", name, labels, q, int64(quantile(vals, q)))
	}
}

func tierLabel(t string) string {
	if t == "" {
		return "none"
	}
	return t
}

// writeReviewMetrics adds the review-latency, court, concentration and router series. They're all computed from
// SQLite at scrape time; nothing here changes the existing series.
func (s *Server) writeReviewMetrics(b *strings.Builder, prs []*db.PullRequest, now time.Time) error {
	history, err := s.store.ListReviewHistory(now.Add(-2 * metricsWindow).UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	cutoff := now.Add(-metricsWindow)

	// Merged PRs in the window: first human review latency, reviewers per PR, top reviewer's share.
	type merged struct {
		repo, tier   string
		ready, first time.Time
		reviewers    map[string]bool
	}
	byPR := map[string]*merged{}
	for _, h := range history {
		m, _ := time.Parse(time.RFC3339, h.MergedAt)
		if m.Before(cutoff) {
			continue
		}
		key := fmt.Sprintf("%s#%d", h.Repo, h.Number)
		pr, ok := byPR[key]
		if !ok {
			ready, _ := time.Parse(time.RFC3339, h.ReadyAt)
			pr = &merged{repo: shortRepo(h.Repo), tier: tierLabel(h.Tier), ready: ready, reviewers: map[string]bool{}}
			byPR[key] = pr
		}
		at, _ := time.Parse(time.RFC3339, h.SubmittedAt)
		if pr.first.IsZero() || at.Before(pr.first) {
			pr.first = at
		}
		pr.reviewers[h.Reviewer] = true
	}
	latency := map[string][]float64{}
	reviewed := map[string]int{}
	var reviewerSum int
	for _, pr := range byPR {
		k := fmt.Sprintf("repo=%q,tier=%q,", pr.repo, pr.tier)
		latency[k] = append(latency[k], math.Max(0, pr.first.Sub(pr.ready).Seconds()))
		reviewerSum += len(pr.reviewers)
		for r := range pr.reviewers {
			reviewed[r]++
		}
	}
	emitGauge(b, "reviews_time_to_first_review_seconds",
		"Ready-for-review to first human review, PRs merged in the last 30 days, by repo and risk tier")
	var keys []string
	for k := range latency {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		emitQuantiles(b, "reviews_time_to_first_review_seconds", k, latency[k])
	}
	emitGauge(b, "reviews_first_review_prs", "PRs merged in the last 30 days with a human review, by repo and risk tier")
	for _, k := range keys {
		fmt.Fprintf(b, "reviews_first_review_prs{%s} %d\n", strings.TrimSuffix(k, ","), len(latency[k]))
	}
	emitGauge(b, "reviews_reviewers_per_pr", "Mean distinct human reviewers per PR merged in the last 30 days")
	emitGauge(b, "reviews_top_reviewer_share", "Share of PRs merged in the last 30 days reviewed by the busiest reviewer")
	if len(byPR) > 0 {
		top := 0
		for _, n := range reviewed {
			top = max(top, n)
		}
		fmt.Fprintf(b, "reviews_reviewers_per_pr %.3f\n", float64(reviewerSum)/float64(len(byPR)))
		fmt.Fprintf(b, "reviews_top_reviewer_share %.3f\n", float64(top)/float64(len(byPR)))
	}

	// Open PRs, by court: how long it has been someone's move, re-review waits and approved-not-merged. Never by
	// person: /metrics is unauthenticated, and the design keeps no list of who's behind.
	courtWait := map[string][]float64{}
	var rereview, approved []float64
	for _, pr := range prs {
		if pr.Facts == nil || !s.inPolicy(pr.Repo) {
			continue
		}
		var f nag.Facts
		if json.Unmarshal([]byte(*pr.Facts), &f) != nil {
			continue
		}
		c := nag.CourtOf(pr.Title, pr.Draft, f)
		if c.Whose == "nobody" {
			continue
		}
		wait := math.Max(0, now.Sub(c.Since).Seconds())
		courtWait[c.Whose] = append(courtWait[c.Whose], wait)
		switch c.State {
		case "re-review", "changes-addressed", "comment-addressed", "dismissed", "re-requested":
			rereview = append(rereview, wait)
		case "approved":
			approved = append(approved, wait)
		}
	}
	emitGauge(b, "reviews_court_prs", "Open PRs in the policy repos by whose move it is")
	emitGauge(b, "reviews_court_wait_seconds", "Time open PRs have been in the current court, by court")
	for _, court := range []string{"reviewer", "author"} {
		fmt.Fprintf(b, "reviews_court_prs{court=%q} %d\n", court, len(courtWait[court]))
		emitQuantiles(b, "reviews_court_wait_seconds", fmt.Sprintf("court=%q,", court), courtWait[court])
	}
	emitGauge(b, "reviews_rereview_wait_seconds", "How long open PRs with new commits since review have waited for the reviewer")
	emitQuantiles(b, "reviews_rereview_wait_seconds", "", rereview)
	emitGauge(b, "reviews_approved_unmerged_prs", "Open PRs approved with nothing outstanding, not merged")
	fmt.Fprintf(b, "reviews_approved_unmerged_prs %d\n", len(approved))
	emitGauge(b, "reviews_approved_unmerged_age_seconds", "Time since approval of open approved-not-merged PRs")
	emitQuantiles(b, "reviews_approved_unmerged_age_seconds", "", approved)

	plan, err := s.store.ListNagPlan(now.Add(-metricsWindow).UTC().Format(time.RFC3339))
	if err != nil {
		return err
	}
	return s.writeRouterMetrics(b, prs, plan, history)
}

// writeRouterMetrics reports the router's own numbers from nag_plan: what it planned, what it held back and why,
// and whether its first choice was the one who reviewed.
func (s *Server) writeRouterMetrics(b *strings.Builder, prs []*db.PullRequest, plan []db.NagPlanRow, history []db.ReviewHistory) error {
	planned := map[string]int{}
	suppressed := map[string]int{}
	firstChoice := map[string]string{} // PR -> first routed recipient
	firstAt := map[string]string{}
	for _, r := range plan {
		if r.WouldSend {
			planned[r.Court]++
		} else {
			suppressed[r.SuppressedBy]++
		}
		key := fmt.Sprintf("%s#%d", r.Repo, r.Number)
		if r.Role == "routed" && r.Recipient != "nobody" && (firstAt[key] == "" || r.At < firstAt[key]) {
			firstChoice[key], firstAt[key] = r.Recipient, r.At
		}
	}
	emitGauge(b, "reviews_nag_planned", "Nag entries planned to be sent in the last 30 days (what live would send), by court")
	for _, c := range []string{"reviewer", "author", "escalation"} {
		fmt.Fprintf(b, "reviews_nag_planned{court=%q} %d\n", c, planned[c])
	}
	emitGauge(b, "reviews_nag_suppressed", "Nag entries held back in the last 30 days, by reason")
	var reasons []string
	for r := range suppressed {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		fmt.Fprintf(b, "reviews_nag_suppressed{reason=%q} %d\n", escapeLabel(r), suppressed[r])
	}

	// Who reviewed each routed PR: merged history plus open PRs' current reviews.
	reviewers := map[string]map[string]bool{}
	add := func(key, login string) {
		if reviewers[key] == nil {
			reviewers[key] = map[string]bool{}
		}
		reviewers[key][login] = true
	}
	for _, h := range history {
		add(fmt.Sprintf("%s#%d", h.Repo, h.Number), h.Reviewer)
	}
	for _, pr := range prs {
		var f nag.Facts
		if pr.Facts != nil && json.Unmarshal([]byte(*pr.Facts), &f) == nil {
			for _, r := range f.Reviews {
				add(fmt.Sprintf("%s#%d", pr.Repo, pr.Number), r.Login)
			}
		}
	}
	outcome := map[string]int{}
	for key, first := range firstChoice {
		switch {
		case reviewers[key][first]:
			outcome["first_choice_reviewed"]++
		case len(reviewers[key]) > 0:
			outcome["someone_else_reviewed"]++
		default:
			outcome["not_reviewed_yet"]++
		}
	}
	emitGauge(b, "reviews_nag_routed_prs", "PRs the router picked a reviewer for in the last 30 days, by what happened")
	for _, o := range []string{"first_choice_reviewed", "someone_else_reviewed", "not_reviewed_yet"} {
		fmt.Fprintf(b, "reviews_nag_routed_prs{outcome=%q} %d\n", o, outcome[o])
	}

	mode, _ := s.nagMode()
	tripped, _ := s.store.GetConfig(nag.TrippedKey)
	emitGauge(b, "reviews_nag_mode", "The nag's effective mode (1 for the current one)")
	for _, m := range []nag.Mode{nag.Off, nag.Shadow, nag.Digest, nag.Redirect, nag.Live} {
		v := 0
		if m == mode {
			v = 1
		}
		fmt.Fprintf(b, "reviews_nag_mode{mode=%q} %d\n", m, v)
	}
	emitGauge(b, "reviews_nag_tripped", "1 when the nag's cap circuit has tripped it into shadow")
	t := 0
	if tripped != "" {
		t = 1
	}
	fmt.Fprintf(b, "reviews_nag_tripped %d\n", t)
	return nil
}
