package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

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
