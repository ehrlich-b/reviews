package stats

import (
	"math"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

func ts(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }

// A business day is a whole weekday in UTC: Friday noon to Monday noon is 24 business hours, not 72.
func TestBusinessHoursSkipsWeekends(t *testing.T) {
	if h := BusinessHours(ts("2026-10-30T12:00:00Z"), ts("2026-11-02T12:00:00Z"), 0, 0); h != 24 {
		t.Fatalf("Fri noon to Mon noon = %v, want 24", h)
	}
	if h := BusinessHours(ts("2026-10-30T12:00:00Z"), ts("2026-11-02T12:00:00Z"), 9, 17); h != 8 {
		t.Fatalf("09-17 reading = %v, want 8", h)
	}
	if h := BusinessHours(ts("2026-11-02T12:00:00Z"), ts("2026-11-02T10:00:00Z"), 0, 0); h != 0 {
		t.Fatalf("backwards = %v, want 0", h)
	}
}

func pr(repo string, n int, author, created string, reviews ...db.StatsReview) db.StatsPR {
	no := false
	return db.StatsPR{Repo: "o/" + repo, Number: n, Author: author, AuthorKind: "human", CreatedAt: created,
		ReadyAt: created, Draft: &no, MergeKnown: true, Lines: 100, SizeLines: 100, Reviews: reviews}
}

func rv(who, kind, state, at string, commented bool) db.StatsReview {
	return db.StatsReview{Reviewer: who, ReviewerKind: kind, State: state, SubmittedAt: at, Commented: commented}
}

// The author's own review and anything after AsOf never make a PR reviewed, and a bot's review does but is nobody's
// load (the baseline's method); the old personal login is the same person as the work login; bot-authored and
// closed PRs don't need review.
func TestComputeCountsOnlyOthersReviews(t *testing.T) {
	opt := Options{From: ts("2026-10-05T00:00:00Z"), To: ts("2026-10-19T00:00:00Z"), AsOf: ts("2026-10-19T00:00:00Z")}
	merged := pr("catalog", 1, "alice", "2026-10-05T00:00:00Z",
		rv("alice", "human", "COMMENTED", "2026-10-05T01:00:00Z", true),
		rv("coderabbitai", "bot", "COMMENTED", "2026-10-05T01:00:00Z", true),
		rv("bob", "human", "APPROVED", "2026-10-05T04:00:00Z", false))
	merged.MergedAt = "2026-10-06T00:00:00Z"
	waiting := pr("catalog", 2, "old-login", "2026-10-06T00:00:00Z",
		rv("admin-login", "human", "COMMENTED", "2026-10-06T02:00:00Z", true),
		rv("bob", "human", "APPROVED", "2026-10-20T00:00:00Z", false))
	unreviewed := pr("proposals", 3, "bob", "2026-10-07T00:00:00Z", rv("coderabbitai", "bot", "APPROVED", "2026-10-07T01:00:00Z", false))
	unreviewed.MergedAt = "2026-10-08T00:00:00Z"
	bot := pr("catalog", 4, "dependabot", "2026-10-07T00:00:00Z")
	bot.AuthorKind = "bot"
	closed := pr("catalog", 5, "bob", "2026-10-07T00:00:00Z")
	closed.ClosedAt = "2026-10-08T00:00:00Z"

	r := Compute([]db.StatsPR{merged, waiting, unreviewed, bot, closed}, opt)
	if r.NeedsReview != 3 {
		t.Fatalf("needs review = %d, want 3", r.NeedsReview)
	}
	if len(r.FirstReview) != 2 || r.FirstReview[0] != 1 {
		t.Fatalf("first review = %v, want [1 1]: coderabbit's review at 01:00 is the first", r.FirstReview)
	}
	if len(r.Waiting) != 1 || r.Waiting[0].Number != 2 || math.Abs(r.Waiting[0].BusinessDays-9) > 1e-9 {
		t.Fatalf("waiting = %+v, want #2 at 9 business days", r.Waiting)
	}
	if r.Unreviewed["proposals"] != 0 || r.Unreviewed["catalog"] != 0 {
		t.Fatalf("unreviewed = %v: a bot's approval makes a PR reviewed", r.Unreviewed)
	}
	if p := r.People["bob"]; p == nil || p.Reviews != 1 || p.Authored != 1 || p.LinesApproved != 100 || p.ApprovalsNoComment != 1 {
		t.Fatalf("bob = %+v", r.People["bob"])
	}
	if p := r.People["admin-login"]; p == nil || p.Authored != 1 || p.Reviews != 0 {
		t.Fatalf("admin-login = %+v (old-login's PR, own review)", r.People["admin-login"])
	}
	if _, ok := r.People["coderabbitai"]; ok {
		t.Fatal("a bot has load")
	}
	if human := Compute([]db.StatsPR{unreviewed}, Options{From: opt.From, To: opt.To, AsOf: opt.AsOf, HumanOnly: true}); human.Unreviewed["proposals"] != 1 {
		t.Fatal("HumanOnly: a bot's approval alone leaves the PR unreviewed")
	}
}

// Gini is 0 when everyone reviews the same, and grows as one person does more.
func TestGiniAndEvenShare(t *testing.T) {
	r := &Report{People: map[string]*Person{"a": {Reviews: 10}, "b": {Reviews: 10}}}
	if g := r.Gini(); math.Abs(g) > 1e-9 || len(r.Over2x()) != 0 {
		t.Fatalf("even: gini %v, over2x %v", g, r.Over2x())
	}
	r = &Report{People: map[string]*Person{"a": {Reviews: 30}, "b": {Reviews: 1}, "c": {Reviews: 1}, "d": {Reviews: 0}}}
	if g := r.Gini(); math.Abs(g-116.0/192) > 1e-9 {
		t.Fatalf("gini = %v, want %v", g, 116.0/192)
	}
	if o := r.Over2x(); len(o) != 1 || o[0] != "a" {
		t.Fatalf("over2x = %v", o)
	}
}

// The 4-business-hour SLA: a review 3 hours after ready is on time, one 5 hours after is late, and a PR in the
// window still waiting 6 hours is a miss too; one waiting 2 hours isn't scored yet, and one opened before the
// window doesn't count.
func TestFirstReviewSLA(t *testing.T) {
	opt := Options{From: ts("2026-11-02T00:00:00Z"), To: ts("2026-11-04T12:00:00Z"), AsOf: ts("2026-11-04T12:00:00Z")}
	onTime := pr("catalog", 1, "alice", "2026-11-02T09:00:00Z", rv("bob", "human", "APPROVED", "2026-11-02T12:00:00Z", false))
	late := pr("catalog", 2, "alice", "2026-11-02T09:00:00Z", rv("bob", "human", "APPROVED", "2026-11-02T14:00:00Z", false))
	waiting := pr("catalog", 3, "alice", "2026-11-04T06:00:00Z")
	fresh := pr("catalog", 4, "alice", "2026-11-04T10:00:00Z")
	old := pr("catalog", 5, "alice", "2026-10-20T10:00:00Z")
	r := Compute([]db.StatsPR{onTime, late, waiting, fresh, old}, opt)
	s := r.FirstReviewSLA(4)
	if s.OnTime != 1 || s.Late != 1 || s.Waiting != 1 || s.Missed() != 2 || math.Abs(s.MissShare()-2.0/3) > 1e-9 {
		t.Fatalf("SLA = %+v, missed %d, share %.3f; want 1 on time, 1 late, 1 waiting, 2 missed, 0.667", s, s.Missed(), s.MissShare())
	}
	if n := r.WaitingOverCalendar(14 * 24 * time.Hour); n != 1 {
		t.Fatalf("waiting over 14 days = %d, want 1 (the PR opened 10/20)", n)
	}
	if avg, peak := r.MaxPerWeek(); peak != 2 || avg <= 0 {
		t.Fatalf("max per week = %.2f, peak %d; want peak 2", avg, peak)
	}
}
