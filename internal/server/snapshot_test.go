package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ehrlich-b/reviews/internal/db"
)

func TestDashboardSnapshotWarningsAndRecovery(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "dashboard.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var prs []*db.PullRequest
	for i, kind := range []string{"own-approved", "own-changes", "own-waiting", "engaged", "needs-review", "authors-court", "draft", "approved", "skipped"} {
		sha := "new-head"
		pr := &db.PullRequest{
			Repo: "acme/stale", Number: i + 1, Title: "Fixture " + kind, Author: "alice",
			URL: fmt.Sprintf("https://example.test/pull/%d", i+1), TriageBucket: "needs_review",
			CreatedAt: "2026-10-01T00:00:00Z", UpdatedAt: "2026-10-02T00:00:00Z", SyncedAt: "2026-10-03T00:00:00Z", HeadSHA: &sha,
		}
		switch kind {
		case "own-approved":
			pr.Author = "reviewer"
			pr.TriageBucket = "approved"
		case "own-changes":
			pr.Author = "reviewer"
			status := "changes_requested"
			pr.ReviewStatus = &status
		case "own-waiting":
			pr.Author = "reviewer"
		case "engaged":
			engaged := `["reviewer"]`
			pr.EngagedUsers = &engaged
		case "authors-court":
			pr.TriageBucket = "author_court"
		case "draft":
			pr.Draft = true
			pr.TriageBucket = "skipped"
		case "approved":
			pr.TriageBucket = "approved"
		case "skipped":
			pr.TriageBucket = "skipped"
		}
		prs = append(prs, pr)
	}
	prs[1].HeadSHA = nil
	if err := store.ApplyRepoSnapshot("acme/stale", prs, "complete", prs[0].SyncedAt, nil); err != nil {
		t.Fatal(err)
	}
	for _, pr := range prs[:2] {
		if err := store.RecordReview(pr.Repo, pr.Number, "old-head", "approve", "", pr.SyncedAt); err != nil {
			t.Fatal(err)
		}
	}
	fetchError := "fixture page failure"
	if err := store.ApplyRepoSnapshot("acme/stale", nil, "partial", "2026-10-04T00:00:00Z", &fetchError); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyRepoSnapshot("acme/inaccessible", nil, "unavailable", "2026-10-04T00:00:00Z", &fetchError); err != nil {
		t.Fatal(err)
	}
	server := New(store, nil, nil, Config{})
	render := func() string {
		rr := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: "reviews_viewer", Value: "reviewer"})
		server.ServeHTTP(rr, r)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	body := render()
	for _, want := range []string{`id="snapshot-warning"`, "acme/stale", ": partial", "acme/inaccessible", ": unavailable", "no complete snapshot yet", "9 stale", ">review outdated</span>", ">head unknown</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	// Every section must label the retained row, including your own PRs and
	// filtered drafts; a footer alone would hide which repositories are stale.
	cells := regexp.MustCompile(`(?s)<td class="cell-title">.*?</td>`).FindAllString(body, -1)
	if len(cells) != len(prs) {
		t.Fatalf("rendered %d title cells, want %d", len(cells), len(prs))
	}
	for _, cell := range cells {
		if !strings.Contains(cell, `>stale</span>`) {
			t.Errorf("retained row has no stale badge: %s", cell)
		}
	}
	if err := store.ApplyRepoSnapshot("acme/stale", prs, "complete", "2026-10-05T00:00:00Z", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyRepoSnapshot("acme/inaccessible", nil, "complete", "2026-10-05T00:00:00Z", nil); err != nil {
		t.Fatal(err)
	}
	body = render()
	if strings.Contains(body, `id="snapshot-warning"`) || strings.Contains(body, `>stale</span>`) || strings.Contains(body, "9 stale") {
		t.Fatal("complete recovery did not clear stale display")
	}
	if !strings.Contains(body, ">review outdated</span>") {
		t.Fatal("snapshot recovery incorrectly cleared changed-head review status")
	}
}
