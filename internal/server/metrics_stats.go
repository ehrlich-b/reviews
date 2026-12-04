package server

import (
	"fmt"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// statsWindow is the live window: PRs opened in the last 8 weeks, about the span of the baseline report.
const statsWindow = 56 * 24 * time.Hour

// depthWindow is how far back repo depth counts reviews.
const depthWindow = 90 * 24 * time.Hour

// waitingBuckets are business-day age edges for the waiting queue; 3 is the target.
var waitingBuckets = []struct {
	label  string
	before float64
}{{"0-1", 1}, {"1-3", 3}, {"3-10", 10}, {"10-20", 20}, {"20+", -1}}

// statsReport is the live review-load report: every repo the sync sees, not only the policy repos.
func (s *Server) statsReport(now time.Time) (*stats.Report, error) {
	since := now.Add(-depthWindow)
	prs, err := s.store.ListStatsPRs(since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	return stats.Compute(prs, stats.Options{From: now.Add(-statsWindow), To: now, AsOf: now, DepthFrom: since}), nil
}

func emitStatsQuantiles(b *strings.Builder, name, labels string, vals []float64, qs []float64) {
	for _, q := range qs {
		fmt.Fprintf(b, "%s{%squantile=\"%g\"} %.3f\n", name, labels, q, stats.Quantile(vals, q))
	}
}

// emitByRepo writes a quantile series overall and a _by_repo one.
func emitByRepo(b *strings.Builder, name, help string, all []float64, byRepo map[string][]float64) {
	emitGauge(b, name, help)
	emitStatsQuantiles(b, name, "", all, quantiles)
	emitGauge(b, name+"_by_repo", help+", by repo")
	for _, repo := range sortedKeys(byRepo) {
		emitStatsQuantiles(b, name+"_by_repo", fmt.Sprintf("repo=%q,", escapeLabel(repo)), byRepo[repo], quantiles)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// writeStatsMetrics adds one series per row of the review-load table. None names a person.
func (s *Server) writeStatsMetrics(b *strings.Builder, now time.Time) error {
	r, err := s.statsReport(now)
	if err != nil {
		return err
	}

	emitGauge(b, "reviews_stats_unknown_prs", "PRs left out of the review-load series because the mirror doesn't say: open with draft state unknown, closed with merge unknown (until the bridge's facts marker is live)")
	fmt.Fprintf(b, "reviews_stats_unknown_prs{fact=\"draft\"} %d\n", r.UnknownDraft)
	fmt.Fprintf(b, "reviews_stats_unknown_prs{fact=\"merge\"} %d\n", r.UnknownMerge)

	emitGauge(b, "reviews_waiting_prs", "Ready PRs with no review yet, by business days since ready")
	counts := map[string]int{}
	for _, w := range r.Waiting {
		for _, bk := range waitingBuckets {
			if bk.before < 0 || w.BusinessDays < bk.before {
				counts[bk.label]++
				break
			}
		}
	}
	for _, bk := range waitingBuckets {
		fmt.Fprintf(b, "reviews_waiting_prs{business_days=%q} %d\n", bk.label, counts[bk.label])
	}
	emitGauge(b, "reviews_waiting_over_30_days_prs", "Ready PRs with no review yet, ready more than 30 calendar days ago")
	fmt.Fprintf(b, "reviews_waiting_over_30_days_prs %d\n", r.WaitingOverCalendar(30*24*time.Hour))

	// The first-review SLA: the target is 4 business hours; 24 is "waited more than a business day".
	emitGauge(b, "reviews_first_review_sla_missed_prs", "PRs opened in the last 8 weeks whose first review came later than the target (business hours), or that are still waiting past it")
	emitGauge(b, "reviews_first_review_sla_missed_share", "Share of PRs opened in the last 8 weeks that missed the first-review target: late, or still waiting past it, over reviewed plus waiting past it")
	emitGauge(b, "reviews_first_review_sla_waiting_prs", "PRs opened in the last 8 weeks still waiting for a first review past the target")
	for _, h := range []float64{4, 24} {
		sla := r.FirstReviewSLA(h)
		fmt.Fprintf(b, "reviews_first_review_sla_missed_prs{business_hours=\"%g\"} %d\n", h, sla.Missed())
		fmt.Fprintf(b, "reviews_first_review_sla_missed_share{business_hours=\"%g\"} %.3f\n", h, sla.MissShare())
		fmt.Fprintf(b, "reviews_first_review_sla_waiting_prs{business_hours=\"%g\"} %d\n", h, sla.Waiting)
	}
	// What the nag sent, and what it did about each PR still waiting past 4 business hours.
	if err := s.writeNagSentSeries(b, r.SLAWaiting(4), now); err != nil {
		log.Printf("metrics: nag sent metrics: %v", err)
	}
	emitGauge(b, "reviews_first_review_over_business_hours_share", "Share of reviewed PRs opened in the last 8 weeks whose first review took longer than the given business hours")
	for _, h := range []float64{4, 24} {
		fmt.Fprintf(b, "reviews_first_review_over_business_hours_share{business_hours=\"%g\"} %.3f\n", h, stats.Share(append([]float64(nil), r.FirstReview...), h))
	}

	emitByRepo(b, "reviews_time_to_first_review_business_hours",
		"Business hours (weekdays UTC, company holidays off) from ready to first review by someone other than the author, PRs opened in the last 8 weeks",
		r.FirstReview, r.FirstReviewByRepo)

	emitGauge(b, "reviews_review_load_gini", "Gini coefficient of reviews per reviewer, PRs opened in the last 8 weeks")
	fmt.Fprintf(b, "reviews_review_load_gini %.3f\n", r.Gini())
	emitGauge(b, "reviews_review_load_over_2x_people", "Reviewers doing more than twice an even share of reviews")
	fmt.Fprintf(b, "reviews_review_load_over_2x_people %d\n", len(r.Over2x()))
	avg, peak := r.MaxPerWeek()
	emitGauge(b, "reviews_review_load_max_per_week", "The busiest reviewer's PRs reviewed per week, PRs opened in the last 8 weeks")
	fmt.Fprintf(b, "reviews_review_load_max_per_week %.1f\n", avg)
	emitGauge(b, "reviews_review_load_peak_week", "The most PRs one reviewer reviewed in a single week of the last 8")
	fmt.Fprintf(b, "reviews_review_load_peak_week %d\n", peak)
	emitGauge(b, "reviews_review_load_top_share", "Share of reviews done by the n busiest reviewers")
	for _, n := range []int{1, 5, 10} {
		fmt.Fprintf(b, "reviews_review_load_top_share{top=\"%d\"} %.3f\n", n, r.TopShare(n))
	}
	emitGauge(b, "reviews_reviewers", "People with at least one review of a PR opened in the last 8 weeks")
	fmt.Fprintf(b, "reviews_reviewers %d\n", len(r.Reviewers()))
	code, all := r.NeedsReviewPerWeek(s.approvedLane...)
	emitGauge(b, "reviews_needs_review_prs_per_week", "PRs needing review per week, PRs opened in the last 8 weeks: code (without the PRDs in product) and all")
	fmt.Fprintf(b, "reviews_needs_review_prs_per_week{scope=\"code\"} %.1f\n", code)
	fmt.Fprintf(b, "reviews_needs_review_prs_per_week{scope=\"all\"} %.1f\n", all)

	gt := r.GiveTake()
	emitGauge(b, "reviews_give_take_ratio", "Reviews done over PRs authored, across people who authored a PR")
	emitStatsQuantiles(b, "reviews_give_take_ratio", "", stats.Values(gt), []float64{0, 0.25, 0.5, 0.75, 1})
	emitGauge(b, "reviews_give_take_in_band_share", "Share of authors whose give/take is inside 0.7 to 1.5")
	fmt.Fprintf(b, "reviews_give_take_in_band_share %.3f\n", stats.InBand(gt, 0.7, 1.5))

	emitGauge(b, "reviews_repo_qualified_reviewers", "People with 3 or more reviews in the repo in the last 90 days")
	emitGauge(b, "reviews_repo_top_reviewer_share", "The busiest reviewer's share of the repo's reviews in the last 90 days")
	for _, repo := range sortedKeys(r.RepoReviews) {
		q, top := r.Depth(repo)
		fmt.Fprintf(b, "reviews_repo_qualified_reviewers{repo=%q} %d\n", escapeLabel(repo), q)
		fmt.Fprintf(b, "reviews_repo_top_reviewer_share{repo=%q} %.3f\n", escapeLabel(repo), top)
	}

	emitGauge(b, "reviews_top_pairs_share", "Share of reviews from the 20 most frequent author-reviewer pairs")
	fmt.Fprintf(b, "reviews_top_pairs_share %.3f\n", r.TopPairsShare(20))

	emitGauge(b, "reviews_unreviewed_merged_prs", "PRs opened in the last 8 weeks and merged with no review by someone other than the author, by repo")
	for _, repo := range sortedKeys(r.Merged) {
		fmt.Fprintf(b, "reviews_unreviewed_merged_prs{repo=%q} %d\n", escapeLabel(repo), r.Unreviewed[repo])
	}

	lpw := stats.Values(r.LinesPerWeek())
	emitGauge(b, "reviews_approvals_without_comment_share", "Share of approvals with no body and no inline comment")
	fmt.Fprintf(b, "reviews_approvals_without_comment_share %.3f\n", r.NoCommentShare())
	emitGauge(b, "reviews_approvals_without_comment_share_by_reviewer", "Share of approvals with no comment, across the 10 busiest reviewers who approved anything (quantile 0 is the lowest, 1 the highest)")
	emitStatsQuantiles(b, "reviews_approvals_without_comment_share_by_reviewer", "", r.NoCommentByReviewer(10), []float64{0, 0.5, 1})
	emitGauge(b, "reviews_lines_approved_per_week", "Changed lines approved per approver per week, across approvers")
	emitStatsQuantiles(b, "reviews_lines_approved_per_week", "", lpw, quantiles)
	emitGauge(b, "reviews_lines_approved_over_10k_people", "Approvers above 10,000 changed lines approved a week")
	over := 0
	for _, v := range lpw {
		if v > 10000 {
			over++
		}
	}
	fmt.Fprintf(b, "reviews_lines_approved_over_10k_people %d\n", over)

	emitByRepo(b, "reviews_cycle_time_business_hours",
		"Business hours (weekdays UTC, company holidays off) from ready to merge, PRs opened in the last 8 weeks", r.Cycle, r.CycleByRepo)
	emitByRepo(b, "reviews_pr_size_lines",
		"Changed lines per PR without generated files and lockfiles, PRs opened in the last 8 weeks", r.Size, r.SizeByRepo)
	emitGauge(b, "reviews_pr_size_over_400_share", "Share of PRs above 400 changed lines")
	fmt.Fprintf(b, "reviews_pr_size_over_400_share %.3f\n", stats.Share(r.Size, 400))
	return nil
}

// handleReviewLoad is the per-person view behind admin auth: reviews and PRs a week, give/take and lines approved.
func (s *Server) handleReviewLoad(w http.ResponseWriter, r *http.Request) {
	rep, err := s.statsReport(time.Now())
	if err != nil {
		log.Printf("review load: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	logins := sortedKeys(rep.People)
	sort.SliceStable(logins, func(i, j int) bool { return rep.People[logins[i]].Reviews > rep.People[logins[j]].Reviews })
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "PRs opened in the last 8 weeks (%.0f weeks), every repo the sync sees. No capacity weights.\n\n", rep.Weeks)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "login\treviews/week\tpeak week\tPRs authored/week\tgive/take\tlines approved/week\tapprovals without comment")
	for _, l := range logins {
		p := rep.People[l]
		gt := "-"
		if p.Authored > 0 {
			gt = fmt.Sprintf("%.2f", float64(p.Reviews)/float64(p.Authored))
		}
		nc := "-"
		if p.Approvals > 0 {
			nc = fmt.Sprintf("%d/%d", p.ApprovalsNoComment, p.Approvals)
		}
		fmt.Fprintf(tw, "%s\t%.1f\t%d\t%.1f\t%s\t%.0f\t%s\n", l, float64(p.Reviews)/rep.Weeks, p.PeakWeek,
			float64(p.Authored)/rep.Weeks, gt, float64(p.LinesApproved)/rep.Weeks, nc)
	}
	tw.Flush()
}

// handleDigest is the Monday digest to leads in shadow: what it would say and to whom, rendered on request. It is a
// page only: nothing sends it and nothing is recorded.
func (s *Server) handleDigest(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	since := now.Add(-depthWindow)
	prs, err := s.store.ListStatsPRs(since.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("digest: %v", err)
		http.Error(w, "internal error", 500)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(MondayDigest(prs, now, s.digestLeads, s.approvedLane)))
}

// lastWeek is the Monday-to-Monday (UTC) week before the one now is in.
func lastWeek(now time.Time) (from, to time.Time) {
	d := now.UTC()
	to = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
	for to.Weekday() != time.Monday {
		to = to.AddDate(0, 0, -1)
	}
	return to.AddDate(0, 0, -7), to
}

// nextMonday10 is the next Monday 10:00 in New York at or after now: when the digest would go out.
func nextMonday10(now time.Time) time.Time {
	loc := nag.Location("")
	l := now.In(loc)
	for d := 0; d < 8; d++ {
		day := l.AddDate(0, 0, d)
		at := time.Date(day.Year(), day.Month(), day.Day(), 10, 0, 0, 0, loc)
		if at.Weekday() == time.Monday && !at.Before(l) {
			return at
		}
	}
	return l
}

// MondayDigest is the digest text: last week's PRs against the targets, the queue as it stands, and where
// load and depth are off target. Leads are DIGEST_LEADS (GitHub logins); with none, nobody would get it.
//
// approvedLane (APPROVED_LANE_REPOS, repo names without the owner) are repos where merging without review is the
// approved process, such as a PRD repo: left out of the unreviewed-merge count and of code PRs per week.
func MondayDigest(prs []db.StatsPR, now time.Time, leads, approvedLane []string) string {
	from, to := lastWeek(now)
	week := stats.Compute(prs, stats.Options{From: from, To: to, AsOf: now})
	live := stats.Compute(prs, stats.Options{From: now.Add(-statsWindow), To: now, AsOf: now, DepthFrom: now.Add(-depthWindow)})
	var b strings.Builder
	to2 := "nobody (DIGEST_LEADS is empty)"
	if len(leads) > 0 {
		to2 = strings.Join(leads, ", ")
	}
	fmt.Fprintf(&b, "Monday digest, shadow: nothing sends this.\nTo: %s\nWould send: %s\n\n", to2, nextMonday10(now).Format("Mon Jan 2 3:04 PM MST"))
	fmt.Fprintf(&b, "*Review load, week of %s* (PRs opened %s to %s)\n", from.Format("Jan 2"), from.Format("Mon Jan 2"), to.AddDate(0, 0, -1).Format("Mon Jan 2"))
	fr := append([]float64(nil), week.FirstReview...)
	sla := week.FirstReviewSLA(4)
	fmt.Fprintf(&b, "- PRs needing review: %d\n", week.NeedsReview)
	fmt.Fprintf(&b, "- Time to first review: p50 %.1f, p75 %.1f, p90 %.1f business hours (target p75 4, p90 8)\n",
		stats.Quantile(fr, .5), stats.Quantile(fr, .75), stats.Quantile(fr, .9))
	fmt.Fprintf(&b, "- Missed the 4-hour first-review SLA: %d of %d (%.0f%%)\n", sla.Missed(), sla.Late+sla.OnTime+sla.Waiting, sla.MissShare()*100)
	merged, unrev := 0, 0
	for repo, n := range week.Merged {
		if slices.Contains(approvedLane, repo) {
			continue
		}
		merged += n
		unrev += week.Unreviewed[repo]
	}
	fmt.Fprintf(&b, "- Merged with no review (outside the approved lanes): %d of %d (target 0)\n", unrev, merged)

	fmt.Fprintf(&b, "\n*Waiting for a first review now*: %d; %d older than 3 business days (target 0), %d older than 30 days\n",
		len(live.Waiting), live.WaitingOver(3), live.WaitingOverCalendar(30*24*time.Hour))
	for i, wt := range live.Waiting {
		if i == 5 {
			break
		}
		fmt.Fprintf(&b, "- %s#%d: %.1f business days\n", wt.Repo, wt.Number, wt.BusinessDays)
	}

	fmt.Fprintf(&b, "\n*Last 8 weeks against target*\n")
	fmt.Fprintf(&b, "- Load Gini %.2f (target < 0.3); top 5 reviewers do %.0f%% of reviews\n", live.Gini(), live.TopShare(5)*100)
	if over := live.Over2x(); len(over) > 0 {
		var names []string
		for _, l := range over {
			names = append(names, fmt.Sprintf("%s %.1f/week", l, float64(live.People[l].Reviews)/live.Weeks))
		}
		fmt.Fprintf(&b, "- Above 2x an even share (target nobody): %s\n", strings.Join(names, ", "))
	}
	fmt.Fprintf(&b, "- Fixed pairs: %.0f%% of reviews from the top 20 pairs (target <= 25%%)\n", live.TopPairsShare(20)*100)
	fmt.Fprintf(&b, "- Give/take inside 0.7-1.5: %.0f%% of people\n", stats.InBand(live.GiveTake(), .7, 1.5)*100)
	var thin []string
	for _, repo := range sortedKeys(live.RepoReviews) {
		total := 0
		for _, n := range live.RepoReviews[repo] {
			total += n
		}
		if q, _ := live.Depth(repo); q < 4 && total >= 10 {
			thin = append(thin, fmt.Sprintf("%s %d", repo, q))
		}
	}
	if len(thin) > 0 {
		fmt.Fprintf(&b, "- Repos below 4 qualified reviewers (3+ reviews in 90 days, 10+ reviews): %s\n", strings.Join(thin, ", "))
	}
	return b.String()
}
