package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// The digest scores last week (Monday to Monday UTC), lists the oldest waiting PRs, names who it would go to and
// when, and says nothing sends it.
func TestMondayDigest(t *testing.T) {
	no := false
	now := time.Date(2026, 11, 11, 15, 0, 0, 0, time.UTC) // Wed: last week is Mon 11/2 to Mon 11/9
	prs := []db.StatsPR{
		{Repo: "acme/api", Number: 1, Author: "alice", AuthorKind: "human", CreatedAt: "2026-11-03T10:00:00Z",
			ReadyAt: "2026-11-03T10:00:00Z", MergedAt: "2026-11-04T10:00:00Z", ClosedAt: "2026-11-04T10:00:00Z",
			Draft: &no, MergeKnown: true, Reviews: []db.StatsReview{
				{Reviewer: "bob", ReviewerKind: "human", State: "APPROVED", SubmittedAt: "2026-11-03T16:00:00Z"}}},
		{Repo: "acme/api", Number: 2, Author: "bob", AuthorKind: "human", CreatedAt: "2026-11-05T10:00:00Z",
			ReadyAt: "2026-11-05T10:00:00Z", MergedAt: "2026-11-05T11:00:00Z", ClosedAt: "2026-11-05T11:00:00Z",
			Draft: &no, MergeKnown: true},
		{Repo: "acme/web", Number: 3, Author: "carol", AuthorKind: "human", CreatedAt: "2026-11-06T10:00:00Z",
			ReadyAt: "2026-11-06T10:00:00Z", Draft: &no, MergeKnown: true},
	}
	got := MondayDigest(prs, now, []string{"lead-one", "lead-two"}, []string{"prds"})
	for _, want := range []string{
		"shadow: nothing sends this",
		"To: lead-one, lead-two",
		"Would send: Mon Nov 16 10:00 AM EST",
		"week of Nov 2",
		"PRs needing review: 3",
		"p50 6.0, p75 6.0, p90 6.0 business hours",
		"Missed the 4-hour first-review SLA: 2 of 2 (100%)",
		"Merged with no review (outside the approved lanes): 1 of 2",
		"Waiting for a first review now*: 1",
		"- acme/web#3:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("digest missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(MondayDigest(nil, now, nil, nil), "nobody (DIGEST_LEADS is empty)") {
		t.Error("an empty lead list should say nobody gets it")
	}
}

// With REVIEWS_CALIBRATION_DB set, print the digest as it would have read on Monday 10/26 from real data.
func TestMondayDigestSample(t *testing.T) {
	path := os.Getenv("REVIEWS_CALIBRATION_DB")
	if path == "" {
		t.Skip("set REVIEWS_CALIBRATION_DB")
	}
	store, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 10, 26, 14, 0, 0, 0, time.UTC)
	prs, err := store.ListStatsPRs(now.Add(-depthWindow).Format(time.RFC3339), now.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + MondayDigest(prs, now, []string{"lead-a", "lead-b"}, strings.Split(os.Getenv("APPROVED_LANE_REPOS"), ",")))
}
