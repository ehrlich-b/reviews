package nag

import (
	"fmt"
	"hash/fnv"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/stats"
)

// TestCadenceReplay replays a baseline window (PRs opened 9/1 to 10/28) under each NAG_CADENCE and
// reports time to first review by the baseline's own definition (stats.Compute: business hours, weekdays UTC, a
// bot's review counts). Real data never lives in this repo: set REVIEWS_CALIBRATION_DB to a GitHub data cache,
// and REPLAY_POLICY_REPOS to the nag's repos (comma-separated owner/repo; empty means every repo).
//
// The model: each nag is a contact; at each contact the routed reviewer acts with probability P (a stable draw per
// PR and contact) and submits a review D working hours later (New York, 09:00-17:00). A PR's first review is the
// earlier of what really happened and the first acted-on contact. Contacts stop at the real first review, at the
// merge or close, and at the window's end. Only PRs in the nag's repos are nagged.
//   - daily: the reviewer's 30-minute slot between 13:00 and 17:00 New York, every weekday from the day the PR
//     has waited the threshold (8 working hours; 4 for High).
//   - prompt: a queue DM 10 minutes after ready (a sync and a tick), or at 09:00 if that's outside working hours;
//     then the 10:00-10:30 digest every weekday after.
func TestCadenceReplay(t *testing.T) {
	path := os.Getenv("REVIEWS_CALIBRATION_DB")
	if path == "" {
		t.Skip("set REVIEWS_CALIBRATION_DB to a GitHub data calibration cache")
	}
	store, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	from, to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	prs, err := store.ListStatsPRs(from.Format(time.RFC3339), to.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	policy := map[string]bool{}
	for _, r := range strings.Split(os.Getenv("REPLAY_POLICY_REPOS"), ",") {
		if r = strings.TrimSpace(r); r != "" {
			policy[r] = true
		}
	}
	inScope := func(p db.StatsPR) bool { return len(policy) == 0 || policy[p.Repo] }
	ny := Location("")

	q := func(v []float64) string {
		v = append([]float64(nil), v...)
		return fmt.Sprintf("p50 %.1f, p75 %.1f, p90 %.1f", stats.Quantile(v, .5), stats.Quantile(v, .75), stats.Quantile(v, .9))
	}
	report := func(name string, ps []db.StatsPR) (scoped, all *stats.Report) {
		var sc []db.StatsPR
		for _, p := range ps {
			if inScope(p) {
				sc = append(sc, p)
			}
		}
		opt := stats.Options{From: from, To: to, AsOf: to}
		scoped, all = stats.Compute(sc, opt), stats.Compute(ps, opt)
		t.Logf("| %s | %s (n=%d), %.0f%% over 4h | %s (n=%d), %.0f%% over 4h |", name,
			q(scoped.FirstReview), len(scoped.FirstReview), stats.Share(append([]float64(nil), scoped.FirstReview...), 4)*100,
			q(all.FirstReview), len(all.FirstReview), stats.Share(append([]float64(nil), all.FirstReview...), 4)*100)
		return scoped, all
	}
	draw := func(key string, k int) float64 {
		h := fnv.New32a()
		fmt.Fprintf(h, "%s#%d", key, k)
		return float64(h.Sum32()%10000) / 10000
	}
	// actualFirst is the PR's real first review by someone other than the author, as stats counts it.
	actualFirst := func(p db.StatsPR) time.Time {
		var first time.Time
		for _, r := range p.Reviews {
			at, _ := time.Parse(time.RFC3339, r.SubmittedAt)
			if r.Reviewer == p.Author || at.After(to) {
				continue
			}
			if first.IsZero() || at.Before(first) {
				first = at
			}
		}
		return first
	}
	contacts := func(p db.StatsPR, cadence Cadence) []time.Time {
		ready, _ := time.Parse(time.RFC3339, p.ReadyAt)
		end := to
		for _, s := range []string{p.MergedAt, p.ClosedAt} {
			if c, err := time.Parse(time.RFC3339, s); err == nil && c.Before(end) {
				end = c
			}
		}
		if a := actualFirst(p); !a.IsZero() && a.Before(end) {
			end = a
		}
		key := fmt.Sprintf("%s#%d", p.Repo, p.Number)
		var out []time.Time
		switch cadence {
		case Daily:
			thr := standardThreshold
			if p.Tier == "high" {
				thr = highThreshold
			}
			c := NextSlot(AddWorkingHours(ready, thr, ny).In(ny), key)
			for ; c.Before(end); c = NextSlot(c.Add(SlotLength), key) {
				out = append(out, c.Add(SlotLength/2))
			}
		case Prompt:
			q := NextWorkingMoment(ready.Add(10 * time.Minute).In(ny))
			if q.Before(end) {
				out = append(out, q)
			}
			for d := NextDigest(q.Add(time.Minute), key); d.Before(end); d = NextDigest(d.Add(SlotLength), key) {
				out = append(out, d.Add(SlotLength/2))
			}
		}
		return out
	}
	replay := func(cadence Cadence, p, d float64) []db.StatsPR {
		out := make([]db.StatsPR, len(prs))
		for i, pr := range prs {
			out[i] = pr
			if !inScope(pr) || pr.ReadyAt == "" {
				continue
			}
			for k, c := range contacts(pr, cadence) {
				if draw(fmt.Sprintf("%s#%d", pr.Repo, pr.Number), k) >= p {
					continue
				}
				at := AddWorkingHours(c, d, ny)
				out[i].Reviews = append(append([]db.StatsReview(nil), pr.Reviews...), db.StatsReview{Key: "sim",
					Reviewer: "nagged-reviewer", ReviewerKind: "human", State: "COMMENTED", SubmittedAt: at.UTC().Format(time.RFC3339)})
				break
			}
		}
		return out
	}

	t.Logf("| reading | nag's repos: first review, business hours | every repo |")
	t.Logf("|---|---|---|")
	actual, _ := report("actual (no nag)", prs)
	for _, m := range []struct{ p, d float64 }{{1, 1}, {0.5, 1}, {1, 2}, {0.5, 2}} {
		for _, c := range []Cadence{Daily, Prompt} {
			r, _ := report(fmt.Sprintf("%s, %.0f%% act on each nag within %.0f working hour(s)", c, m.p*100, m.d), replay(c, m.p, m.d))
			if c == Prompt && m.p == 1 && m.d == 1 {
				if stats.Quantile(append([]float64(nil), r.FirstReview...), .75) > 4 {
					t.Errorf("prompt cadence with everyone acting within an hour should reach p75 <= 4")
				}
			}
			if len(r.FirstReview) < len(actual.FirstReview) {
				t.Errorf("%s: a nag never takes a review away (%d < %d)", c, len(r.FirstReview), len(actual.FirstReview))
			}
		}
	}
}
