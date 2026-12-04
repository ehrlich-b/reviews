package stats

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// TestCalibrationBaseline checks the live series against a baseline report on a calibration cache. Both are real
// data, so neither lives in this repo: set REVIEWS_CALIBRATION_DB to the cache and REVIEWS_CALIBRATION_EXPECTED to
// a JSON file holding the baseline window and the expected value of each check, or the test skips:
//
//	{"from": "2026-01-01", "to": "2026-02-26", "lane": "docs",
//	 "checks": {"needs review": "1200", "first review": "1.0/10.0/30.0", ...},
//	 "depth": {"api": "12/20%"}}
//
// Every check the test computes must be in the file (a missing one fails), and every check in the file must be
// computed. "baseline method: ..." checks use the baseline's own reading (bridge PRs as the bridge bot's). "lane" is
// the baseline's approved-lane repo; when it's empty, APPROVED_LANE_REPOS is used.
func TestCalibrationBaseline(t *testing.T) {
	path, expPath := os.Getenv("REVIEWS_CALIBRATION_DB"), os.Getenv("REVIEWS_CALIBRATION_EXPECTED")
	if path == "" || expPath == "" {
		t.Skip("set REVIEWS_CALIBRATION_DB to a calibration cache and REVIEWS_CALIBRATION_EXPECTED to its expected values")
	}
	var exp struct {
		From, To, Lane string
		Checks         map[string]string
		Depth          map[string]string
	}
	raw, err := os.ReadFile(expPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &exp); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	from, err1 := time.Parse("2006-01-02", exp.From)
	to, err2 := time.Parse("2006-01-02", exp.To)
	if err1 != nil || err2 != nil {
		t.Fatalf("expected file: from %q, to %q: want YYYY-MM-DD", exp.From, exp.To)
	}
	prs, err := store.ListStatsPRs(from.Format(time.RFC3339), to.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	r := Compute(prs, Options{From: from, To: to, AsOf: to})
	lane := exp.Lane
	if lane == "" {
		lane = os.Getenv("APPROVED_LANE_REPOS")
	}
	if lane == "" {
		t.Skip("set the expected file's lane or APPROVED_LANE_REPOS to the baseline's approved-lane repo")
	}
	seen := map[string]bool{}
	defer func() {
		for name := range exp.Checks {
			if !seen[name] {
				t.Errorf("the expected file has check %q, which the test doesn't compute", name)
			}
		}
	}()
	base := Compute(prs, Options{From: from, To: to, AsOf: to, BridgeAsBot: true})

	check := func(name, got string) {
		t.Helper()
		seen[name] = true
		want, ok := exp.Checks[name]
		if !ok {
			t.Errorf("%s = %s, not in the expected file", name, got)
		} else if got != want {
			t.Errorf("%s = %s, want %s", name, got, want)
		}
	}
	q := func(v []float64) string {
		v = append([]float64(nil), v...)
		return fmt.Sprintf("%.1f/%.1f/%.1f", Quantile(v, .5), Quantile(v, .75), Quantile(v, .9))
	}
	pct := func(v float64) string { return fmt.Sprintf("%.0f%%", math.Round(v*100)) }

	check("needs review", fmt.Sprint(r.NeedsReview))
	check("waiting", fmt.Sprint(len(r.Waiting)))
	check("waiting over 30 days", fmt.Sprint(r.WaitingOverCalendar(30*24*time.Hour)))
	check("waiting over 3 business days", fmt.Sprint(r.WaitingOver(3)))
	check("baseline method: waiting", fmt.Sprint(len(base.Waiting)))
	check("first review", q(r.FirstReview))
	check("first review n", fmt.Sprint(len(r.FirstReview)))
	check("baseline method: first review", q(base.FirstReview))
	avg, peak := r.MaxPerWeek()
	check("max per week", fmt.Sprintf("%.1f/%d", avg, peak))
	bavg, _ := base.MaxPerWeek()
	check("baseline method: max per week", fmt.Sprintf("%.1f", bavg))
	check("gini", fmt.Sprintf("%.2f", r.Gini()))
	check("over 2x", fmt.Sprint(len(r.Over2x())))
	gt := Values(r.GiveTake())
	check("give/take", fmt.Sprintf("%.2f-%.2f n=%d", Quantile(gt, 0), Quantile(gt, 1), len(gt)))
	check("give/take in band", pct(InBand(r.GiveTake(), .7, 1.5)))
	if len(exp.Depth) == 0 {
		t.Error("the expected file has no depth checks")
	}
	for repo, want := range exp.Depth {
		n, top := r.Depth(repo)
		if got := fmt.Sprintf("%d/%s", n, pct(top)); got != want {
			t.Errorf("depth %s = %s, want %s", repo, got, want)
		}
	}
	check("fixed pairs", pct(r.TopPairsShare(20)))
	merged, unrev := 0, 0
	for repo, n := range r.Merged {
		merged += n
		unrev += r.Unreviewed[repo]
	}
	check("unreviewed merges", fmt.Sprintf("%d of %d, %d in the approved lane", unrev, merged, r.Unreviewed[lane]))
	if nc := r.NoCommentByReviewer(10); len(nc) > 0 {
		check("no comment by reviewer", fmt.Sprintf("%s-%s", pct(nc[0]), pct(nc[len(nc)-1])))
	}
	check("no comment overall", pct(r.NoCommentShare()))
	lpw := Values(r.LinesPerWeek())
	check("top lines approved", fmt.Sprintf("%.0f", Quantile(lpw, 1)))
	check("above 10k lines", fmt.Sprint(int(math.Round(Share(lpw, 10000)*float64(len(lpw))))))
	check("top 5 / top 10", pct(r.TopShare(5))+"/"+pct(r.TopShare(10)))
	code, all := r.NeedsReviewPerWeek(lane)
	check("needing review per week", fmt.Sprintf("%.0f (%.0f)", code, all))
	check("people who review", fmt.Sprint(len(r.Reviewers())))
	check("wait more than a business day", fmt.Sprintf("%.2f", Share(append([]float64(nil), r.FirstReview...), 24)))
	check("cycle time", q(r.Cycle))
	check("PR size", q(r.Size))

	// The 4-business-hour SLA has no row in the baseline. Its share must agree with the first-review quantiles: when
	// p50 < 4 < p75, between a quarter and a half of the reviewed PRs miss it.
	sla := r.FirstReviewSLA(4)
	if sla.Late+sla.OnTime != len(r.FirstReview) {
		t.Errorf("SLA counts %d reviewed PRs, want %d", sla.Late+sla.OnTime, len(r.FirstReview))
	}
	fr := append([]float64(nil), r.FirstReview...)
	if len(fr) > 0 && Quantile(fr, .5) < 4 && Quantile(fr, .75) > 4 {
		if late := float64(sla.Late) / float64(len(r.FirstReview)); late <= .25 || late >= .5 {
			t.Errorf("late share %.2f, want between 0.25 and 0.5", late)
		}
	}
	t.Logf("4h SLA: %d late, %d on time, %d still waiting past it in the window; missed %d (%.0f%%)",
		sla.Late, sla.OnTime, sla.Waiting, sla.Missed(), sla.MissShare()*100)
}
