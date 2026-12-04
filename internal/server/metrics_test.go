package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ehrlich-b/reviews/internal/db"
)

// Regression: /metrics must not panic when a team appears only among merged-PR
// authors (an unassigned merged author) while no open PR is unassigned. The WIP
// gauge loops previously indexed a nil *teamMetrics for that team and panicked,
// blanking the entire scrape.
func TestMetricsMergedOnlyTeamNoPanic(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	if err := store.CreateTeam("alpha"); err != nil {
		t.Fatal(err)
	}
	if err := store.AddTeamMembership("alpha", "assigned_user"); err != nil {
		t.Fatal(err)
	}
	// Only open PR is by an assigned author -> _unassigned is NOT in open-PR stats.
	if err := store.UpsertPR(&db.PullRequest{
		Repo: "org/x", Number: 1, Title: "open pr", Author: "assigned_user",
		URL: "http://x", TriageBucket: "needs_review",
		UpdatedAt: "2026-06-01T00:00:00Z", SyncedAt: "2026-06-01T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	// Merged PR by a teamless author -> _unassigned IS in merged stats only.
	if err := store.UpsertMergedPR("org/x", 2, "teamless_user", "2026-06-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}

	srv := &Server{store: store}
	rr := httptest.NewRecorder()
	srv.handleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		`reviews_wip_prs{team="_unassigned"} 0`,
		`reviews_wip_prs{team="alpha"} 1`,
		`reviews_merged_prs_total{team="_unassigned"} 1`,
		`reviews_merged_prs_total{team="alpha"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}

func TestReviewMetrics(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()
	now := time.Now().UTC()
	iso := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	store.CreateTeam("core")
	store.AddTeamMembership("core", "admin-login")
	// A bridge-shipped PR is stored under its real author, so it counts for that author's team.
	waiting := `{"author":"admin-login","author_kind":"bridge","created_at":"` + iso(-50*time.Hour) + `","requested":["bob"]}`
	approved := `{"author":"carol","author_kind":"human","created_at":"` + iso(-80*time.Hour) + `","reviews":[{"login":"bob","state":"APPROVED","at":"` + iso(-10*time.Hour) + `"}]}`
	for i, f := range []string{waiting, approved} {
		author := map[int]string{0: "admin-login", 1: "carol"}[i]
		if err := store.UpsertPR(&db.PullRequest{Repo: "acme/catalog", Number: i + 1, Title: "t", Author: author, URL: "u",
			TriageBucket: "needs_review", CreatedAt: iso(-80 * time.Hour), UpdatedAt: iso(0), SyncedAt: iso(0), Facts: &f}); err != nil {
			t.Fatal(err)
		}
	}
	store.UpsertReviewHistory([]db.ReviewHistory{
		{Repo: "acme/catalog", Number: 9, Author: "carol", Reviewer: "bob", SubmittedAt: iso(-46 * time.Hour), ReadyAt: iso(-48 * time.Hour), MergedAt: iso(-40 * time.Hour), Tier: "high", Files: "[]"},
		{Repo: "acme/catalog", Number: 9, Author: "carol", Reviewer: "dave", SubmittedAt: iso(-45 * time.Hour), ReadyAt: iso(-48 * time.Hour), MergedAt: iso(-40 * time.Hour), Tier: "high", Files: "[]"},
	})
	store.InsertNagPlan([]db.NagPlanRow{
		{RunID: "r", At: iso(-30 * time.Hour), Day: "d", Mode: "shadow", Recipient: "bob", Repo: "acme/catalog", Number: 9, Court: "reviewer", Role: "routed", Reason: "x", WouldSend: true},
		{RunID: "r", At: iso(-30 * time.Hour), Day: "d", Mode: "shadow", Recipient: "erin", Repo: "acme/catalog", Number: 1, Court: "reviewer", Role: "routed", Reason: "x", SuppressedBy: "window"},
	})

	srv := &Server{store: store, policyRepos: []string{"acme/catalog"}}
	rr := httptest.NewRecorder()
	srv.handleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := rr.Body.String()
	for _, want := range []string{
		`reviews_wip_prs{team="core"} 1`,
		`reviews_wip_prs{team="_unassigned"} 1`,
		`reviews_time_to_first_review_seconds{repo="catalog",tier="high",quantile="0.5"} 7200`,
		`reviews_first_review_prs{repo="catalog",tier="high"} 1`,
		`reviews_reviewers_per_pr 2.000`,
		`reviews_top_reviewer_share 1.000`,
		`reviews_court_prs{court="reviewer"} 1`,
		`reviews_court_prs{court="author"} 1`,
		`reviews_approved_unmerged_prs 1`,
		`reviews_approved_unmerged_age_seconds{quantile="0.5"} 3600`, // 36000-36009: the handler reads its own clock
		`reviews_nag_planned{court="reviewer"} 1`,
		`reviews_nag_suppressed{reason="window"} 1`,
		`reviews_nag_routed_prs{outcome="first_choice_reviewed"} 1`,
		`reviews_nag_routed_prs{outcome="not_reviewed_yet"} 1`,
		`reviews_nag_mode{mode="off"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q", want)
		}
	}
	// /metrics is unauthenticated: it never lists who has reviews waiting on them (design §3, no list of who's behind).
	if strings.Contains(body, `reviewer="`) {
		t.Errorf("metrics name a reviewer")
	}
	if t.Failed() {
		t.Log(body)
	}
}
